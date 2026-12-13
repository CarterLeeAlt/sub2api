package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/resources"
)

const OpenAIOfficialPricingURL = "https://developers.openai.com/api/docs/pricing.md"
const officialPriceCheckInterval = 10 * time.Minute
const officialPriceParseErrorHeartbeatInterval = 6 * time.Hour

// OfficialPricingDocument preserves HTTP validators separately from the content version.
type OfficialPricingDocument struct {
	Body        []byte
	ETag        string
	NotModified bool
}

// OfficialPricingFetcher uses the same configured transport as the upstream catalog.
type OfficialPricingFetcher interface {
	FetchOfficialPricing(context.Context, string) (OfficialPricingDocument, error)
}

// PlatformPriceRate stores USD per million tokens. nil means unavailable, never free.
// Time bounds are inclusive at From and exclusive at Until.
type PlatformPriceRate struct {
	Tier                   string     `json:"tier"`
	Context                string     `json:"context"`
	ContextThresholdTokens int        `json:"context_threshold_tokens,omitempty"`
	Modality               string     `json:"modality"`
	Input                  *float64   `json:"input"`
	Output                 *float64   `json:"output"`
	CacheRead              *float64   `json:"cache_read"`
	CacheWrite30m          *float64   `json:"cache_write_30m"`
	CacheWrite12h          *float64   `json:"cache_write_12h"`
	CacheReadEndpoints     []string   `json:"cache_read_endpoints,omitempty"`
	EffectiveFrom          *time.Time `json:"effective_from,omitempty"`
	EffectiveUntil         *time.Time `json:"effective_until,omitempty"`
	Timezone               string     `json:"timezone,omitempty"`
}

type PlatformModelPrice struct {
	Model          string              `json:"model"`
	Kind           string              `json:"kind"`
	Source         string              `json:"source"`
	SourceURL      string              `json:"source_url,omitempty"`
	Version        string              `json:"version,omitempty"`
	FallbackReason string              `json:"fallback_reason,omitempty"`
	Rates          []PlatformPriceRate `json:"rates"`
}

type PlatformPricingView struct {
	Platform             string                       `json:"platform"`
	Currency             string                       `json:"currency"`
	Unit                 string                       `json:"unit"`
	SourceURL            string                       `json:"source_url"`
	Version              string                       `json:"version"`
	CheckedAt            *time.Time                   `json:"checked_at"`
	UpdatedAt            *time.Time                   `json:"updated_at"`
	Status               string                       `json:"status"`
	LastError            string                       `json:"last_error"`
	CheckIntervalSeconds int                          `json:"check_interval_seconds"`
	Models               []PlatformPricingModel       `json:"models"`
	UsageCoverage        []PlatformPricingCoverageGap `json:"usage_coverage"`
	Notes                []string                     `json:"notes"`
}

type PlatformPricingModel struct {
	PlatformModelPrice
	Aliases []string `json:"aliases,omitempty"`
}

type PlatformPricingCoverageGap struct {
	AccountID   int64  `json:"account_id"`
	AccountName string `json:"account_name"`
	Reason      string `json:"reason"`
}

// Raw document and metadata are committed together; restore reparses and checks the hash.
type officialPriceSnapshot struct {
	Document  string    `json:"document"`
	ETag      string    `json:"etag"`
	Version   string    `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
	CheckedAt time.Time `json:"checked_at"`
}

type officialPriceParseFailureState struct {
	candidateVersion string
	errText          string
	firstFailedAt    time.Time
	lastLoggedAt     time.Time
	failures         int
}

type officialPricingParseError struct {
	candidateVersion string
	err              error
}

func (e *officialPricingParseError) Error() string { return e.err.Error() }
func (e *officialPricingParseError) Unwrap() error { return e.err }

type platformPriceCatalog struct {
	mu           sync.RWMutex
	updating     bool
	path         string
	fetcher      OfficialPricingFetcher
	now          func() time.Time
	snapshot     officialPriceSnapshot
	models       map[string]PlatformModelPrice
	builtin      map[string]PlatformModelPrice
	notes        []string
	checkedAt    *time.Time
	lastError    string
	parseFailure *officialPriceParseFailureState
}

func newPlatformPriceCatalog(dataDir string, fetcher OfficialPricingFetcher) *platformPriceCatalog {
	c := &platformPriceCatalog{fetcher: fetcher, builtin: builtinOpenAIPrices(), models: make(map[string]PlatformModelPrice)}
	if dataDir != "" {
		c.path = filepath.Join(dataDir, "platform-pricing", "openai.json")
	}
	return c
}

func (c *platformPriceCatalog) restore() {
	if c.path == "" {
		return
	}
	body, err := os.ReadFile(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var snapshot officialPriceSnapshot
	if err == nil {
		err = json.Unmarshal(body, &snapshot)
	}
	if err == nil && (snapshot.Version != pricingDocumentVersion([]byte(snapshot.Document)) || snapshot.UpdatedAt.IsZero() || snapshot.CheckedAt.IsZero()) {
		err = errors.New("invalid official pricing snapshot metadata")
	}
	var models map[string]PlatformModelPrice
	var notes []string
	if err == nil {
		models, notes, err = parseOpenAIOfficialPricing([]byte(snapshot.Document))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.lastError = fmt.Sprintf("restore official pricing: %v", err)
		return
	}
	c.snapshot, c.models, c.notes = snapshot, models, notes
	c.checkedAt = &snapshot.CheckedAt
}

func pricingDocumentVersion(body []byte) string { return fmt.Sprintf("%x", sha256.Sum256(body)) }

// startOpenAIPriceCatalog is independent of third-party sync enablement and intervals.
func (s *PricingService) startOpenAIPriceCatalog() {
	c := s.openAIPrices
	c.restore()
	ctx := s.stopCtx
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.checkOpenAIPriceCatalog(ctx)
		nextDelay := func() time.Duration {
			return s.egress.nextProbeDelay(pricingOpenAIOfficialKey, officialPriceCheckInterval)
		}
		timer := time.NewTimer(nextDelay())
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
				s.checkOpenAIPriceCatalog(ctx)
				timer.Reset(nextDelay())
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (c *platformPriceCatalog) currentTime(tracker *egressProbeTracker) time.Time {
	if tracker != nil && tracker.now != nil {
		return tracker.now().UTC()
	}
	if c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func nonNegativeDuration(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	return d
}

func (c *platformPriceCatalog) recordBackgroundParseFailure(now time.Time, parseErr *officialPricingParseError) (shouldLog, isHeartbeat bool, failures int, duration, snapshotAge time.Duration, hasSnapshot bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.snapshot.UpdatedAt.IsZero() {
		hasSnapshot = true
		snapshotAge = nonNegativeDuration(now.Sub(c.snapshot.UpdatedAt))
	}
	errText := parseErr.Error()
	if c.parseFailure != nil && c.parseFailure.candidateVersion == parseErr.candidateVersion && c.parseFailure.errText == errText {
		c.parseFailure.failures++
		if now.Sub(c.parseFailure.lastLoggedAt) >= officialPriceParseErrorHeartbeatInterval {
			c.parseFailure.lastLoggedAt = now
			return true, true, c.parseFailure.failures, nonNegativeDuration(now.Sub(c.parseFailure.firstFailedAt)), snapshotAge, hasSnapshot
		}
		return false, false, c.parseFailure.failures, nonNegativeDuration(now.Sub(c.parseFailure.firstFailedAt)), snapshotAge, hasSnapshot
	}
	c.parseFailure = &officialPriceParseFailureState{
		candidateVersion: parseErr.candidateVersion,
		errText:          errText,
		firstFailedAt:    now,
		lastLoggedAt:     now,
		failures:         1,
	}
	return true, false, 1, 0, snapshotAge, hasSnapshot
}

func (s *PricingService) checkOpenAIPriceCatalog(ctx context.Context) {
	err := s.openAIPrices.refreshWithProbe(ctx, s.egress)
	if err == nil || ctx.Err() != nil {
		return
	}
	var parseErr *officialPricingParseError
	if errors.As(err, &parseErr) {
		now := s.openAIPrices.currentTime(s.egress)
		shouldLog, isHeartbeat, failures, duration, snapshotAge, hasSnapshot := s.openAIPrices.recordBackgroundParseFailure(now, parseErr)
		if !shouldLog {
			return
		}
		if !isHeartbeat {
			logger.LegacyPrintf("service.pricing", "[Pricing] OpenAI official update failed: %v", parseErr)
			return
		}
		snapshotInfo := "no active snapshot"
		if hasSnapshot {
			snapshotInfo = fmt.Sprintf("active snapshot age %s", snapshotAge.Round(time.Second))
		}
		// Keep parse-failure suppression across transient network blips; report rejected parse count accurately.
		logger.LegacyPrintf("service.pricing", "[Pricing] OpenAI official update still failed (%d rejected parses over %s, %s): %v", failures, duration.Round(time.Second), snapshotInfo, parseErr)
		return
	}
	logger.LegacyPrintf("service.pricing", "[Pricing] OpenAI official update failed: %v", err)
}

var ErrOfficialPricingBusy = errors.New("official pricing update already running")

func (c *platformPriceCatalog) refresh(ctx context.Context) error {
	return c.refreshWithProbe(ctx, nil)
}

func (c *platformPriceCatalog) refreshWithProbe(ctx context.Context, tracker *egressProbeTracker) (err error) {
	c.mu.Lock()
	if c.updating {
		c.mu.Unlock()
		return ErrOfficialPricingBusy
	}
	var attempt egressProbeAttempt
	if tracker != nil {
		var allowed bool
		attempt, allowed = tracker.begin(pricingOpenAIOfficialKey)
		if !allowed {
			c.mu.Unlock()
			return nil
		}
		ctx = attempt.requestContext(ctx)
	}
	c.updating = true
	previous := c.snapshot
	c.mu.Unlock()
	var networkFailure bool
	defer func() {
		now := c.currentTime(tracker)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.updating, c.checkedAt = false, &now
		c.lastError = ""
		if err != nil {
			if networkFailure {
				c.lastError = egressErrorSample(err)
				err = nil // The tracker owns the background log, while the view still reports the failure.
			} else {
				c.lastError = err.Error()
			}
		}
	}()
	if c.fetcher == nil {
		err := errors.New("official pricing transport unavailable")
		if tracker != nil {
			attempt.finish(err)
		}
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	doc, err := c.fetcher.FetchOfficialPricing(ctx, previous.ETag)
	if tracker != nil {
		networkFailure = attempt.finish(err)
	}
	if err != nil {
		return err
	}
	next := previous
	if doc.NotModified {
		if previous.Version == "" {
			return errors.New("official pricing returned 304 without a cached document")
		}
	} else {
		next.Document, next.Version, next.ETag = string(doc.Body), pricingDocumentVersion(doc.Body), doc.ETag
	}
	models, notes, err := parseOpenAIOfficialPricing([]byte(next.Document))
	if err != nil {
		return &officialPricingParseError{candidateVersion: next.Version, err: err}
	}
	now := c.currentTime(tracker)
	next.CheckedAt = now
	if previous.Version != next.Version {
		next.UpdatedAt = next.CheckedAt
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.save(next); err != nil {
		return fmt.Errorf("save official pricing: %w", err)
	}
	c.mu.Lock()
	c.snapshot, c.models, c.notes = next, models, notes
	recovered := c.parseFailure
	c.parseFailure = nil
	c.mu.Unlock()
	if recovered != nil {
		shortVersion := next.Version
		if len(shortVersion) > 12 {
			shortVersion = shortVersion[:12]
		}
		logger.LegacyPrintf("service.pricing", "[Pricing] OpenAI official update recovered after %d rejected parses over %s (version %s)", recovered.failures, nonNegativeDuration(now.Sub(recovered.firstFailedAt)).Round(time.Second), shortVersion)
	}
	return nil
}

func (c *platformPriceCatalog) save(snapshot officialPriceSnapshot) error {
	if c.path == "" {
		return errors.New("official pricing data directory is not configured")
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0755); err != nil {
		return err
	}
	body, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	// A fixed staging path is safe: refresh serializes writers to this catalog.
	staging := c.path + ".pending"
	f, err := os.OpenFile(staging, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(body)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(staging, c.path)
}

// PlatformPricing only resolves exact model IDs within the requested platform.
// OpenAI default billing and consumption use the same immutable catalog snapshots.
func (s *PricingService) PlatformPricing(platform, model string) (PlatformPricingView, error) {
	var names map[string]bool
	if model = strings.TrimSpace(model); model != "" {
		names = map[string]bool{model: true}
	}
	return s.platformPricing(platform, names)
}

// PlatformPricingForModels reads one current price snapshot for the concrete
// in-use set. An empty set stays empty, including when no official cache exists.
func (s *PricingService) PlatformPricingForModels(platform string, models []string) (PlatformPricingView, error) {
	names := make(map[string]bool, len(models))
	for _, model := range models {
		if model = strings.TrimSpace(model); model != "" {
			names[model] = true
		}
	}
	return s.platformPricing(platform, names)
}

func (s *PricingService) platformPricing(platform string, names map[string]bool) (PlatformPricingView, error) {
	if platform != "openai" {
		return PlatformPricingView{}, fmt.Errorf("platform pricing is not configured for %q", platform)
	}
	c := s.openAIPrices
	c.mu.RLock()
	defer c.mu.RUnlock()
	v := PlatformPricingView{Platform: platform, Currency: "USD", Unit: "per_million_tokens", SourceURL: OpenAIOfficialPricingURL,
		Version: c.snapshot.Version, CheckedAt: c.checkedAt, Status: "never", LastError: c.lastError,
		CheckIntervalSeconds: int(officialPriceCheckInterval.Seconds()), Models: []PlatformPricingModel{}, UsageCoverage: []PlatformPricingCoverageGap{}, Notes: append([]string{}, c.notes...)}
	if !c.snapshot.UpdatedAt.IsZero() {
		updated := c.snapshot.UpdatedAt
		v.UpdatedAt = &updated
		v.Status = "ok"
	}
	if c.lastError != "" {
		v.Status = "error"
	}
	if c.updating {
		v.Status = "updating"
	}
	if names == nil {
		names = make(map[string]bool)
		for name := range c.builtin {
			names[name] = true
		}
		for name := range c.models {
			names[name] = true
		}
	}
	for name := range names {
		price, ok := c.models[name]
		if ok {
			price.Version = c.snapshot.Version
		} else {
			price, ok = c.builtin[name]
			if ok {
				price.FallbackReason = "model_not_in_official_catalog"
				if c.snapshot.Version == "" {
					price.FallbackReason = "official_catalog_unavailable"
				}
			} else {
				price = PlatformModelPrice{Model: name, Source: "unpriced", Rates: []PlatformPriceRate{}}
			}
		}
		v.Models = append(v.Models, PlatformPricingModel{PlatformModelPrice: price})
	}
	sort.Slice(v.Models, func(i, j int) bool { return v.Models[i].Model < v.Models[j].Model })
	return v, nil
}

func (s *PricingService) RefreshPlatformPricing(ctx context.Context, platform string) error {
	if platform != "openai" {
		return fmt.Errorf("platform pricing is not configured for %q", platform)
	}
	return s.openAIPrices.refresh(ctx)
}

// Use the distributed catalog directly: remote mirrors and user overrides are not
// upstream built-in prices. In particular, do not use GetModelPricing's family guesses.
var builtinOpenAIPrices = sync.OnceValue(openAIBuiltinPrices)

var builtinModelEntries = sync.OnceValue(func() map[string]json.RawMessage {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(resources.ModelPricing, &entries); err != nil {
		panic(err)
	}
	return entries
})

func isBuiltinOtherPlatformModel(model string) bool {
	// The compatibility gateway carries exact catalog models from other
	// providers. Keep their existing sales prices scoped to that provider.
	name := strings.TrimPrefix(model, "anthropic/")
	var entry LiteLLMRawEntry
	if json.Unmarshal(builtinModelEntries()[name], &entry) != nil {
		return false
	}
	return entry.LiteLLMProvider != "" && entry.LiteLLMProvider != "openai"
}

func openAIBuiltinPrices() map[string]PlatformModelPrice {
	entries := builtinModelEntries()
	result := make(map[string]PlatformModelPrice)
	version := pricingDocumentVersion(resources.ModelPricing)
	for model, body := range entries {
		var raw LiteLLMRawEntry
		if json.Unmarshal(body, &raw) != nil || raw.LiteLLMProvider != "openai" || (raw.Mode != "chat" && raw.Mode != "image_generation") {
			continue
		}
		scale := func(p *float64) *float64 {
			if p == nil {
				return nil
			}
			value := *p * 1e6
			return &value
		}
		kind := "chat"
		if raw.Mode == "image_generation" {
			kind = "image"
		}
		rates := []PlatformPriceRate{}
		if raw.InputCostPerToken != nil || raw.OutputCostPerToken != nil {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				panic(err)
			}
			value := func(key string) *float64 {
				field, exists := fields[key]
				if !exists {
					return nil
				}
				var rate *float64
				if err := json.Unmarshal(field, &rate); err != nil {
					panic(err)
				}
				return scale(rate)
			}
			// The embedded catalog also encodes GPT-5.4's ladder as explicit
			// above_272k cells. Derive its ratios from those cells, not model-name
			// constants, so all service tiers share the catalog's context policy.
			if raw.LongContextInputTokenThreshold == nil && raw.InputCostPerToken != nil && raw.OutputCostPerToken != nil && *raw.InputCostPerToken > 0 && *raw.OutputCostPerToken > 0 {
				longInput, longOutput := value("input_cost_per_token_above_272k_tokens"), value("output_cost_per_token_above_272k_tokens")
				if longInput != nil && longOutput != nil {
					threshold := 272000
					inputFactor, outputFactor := *longInput/(*raw.InputCostPerToken*1e6), *longOutput/(*raw.OutputCostPerToken*1e6)
					raw.LongContextInputTokenThreshold, raw.LongContextInputCostMultiplier, raw.LongContextOutputCostMultiplier = &threshold, &inputFactor, &outputFactor
				}
			}
			for _, tier := range []struct{ name, suffix string }{{"standard", ""}, {"fast", "_priority"}, {"batch", "_batches"}, {"flex", "_flex"}, {"ultrafast", "_ultrafast"}} {
				rate := PlatformPriceRate{Tier: tier.name, Context: "all", Modality: "text", Input: value("input_cost_per_token" + tier.suffix), Output: value("output_cost_per_token" + tier.suffix), CacheRead: value("cache_read_input_token_cost" + tier.suffix), CacheWrite30m: value("cache_creation_input_token_cost" + tier.suffix), CacheWrite12h: value("cache_creation_input_token_cost_above_12hr" + tier.suffix)}
				if rate.Input == nil && rate.Output == nil {
					continue
				}
				if raw.LongContextInputTokenThreshold != nil && *raw.LongContextInputTokenThreshold > 0 && raw.LongContextInputCostMultiplier != nil && raw.LongContextOutputCostMultiplier != nil {
					rate.Context, rate.ContextThresholdTokens = "short", *raw.LongContextInputTokenThreshold
					rates = append(rates, rate)
					long := rate
					long.Context = "long"
					multiply := func(p *float64, factor float64) *float64 {
						if p == nil {
							return nil
						}
						v := *p * factor
						return &v
					}
					long.Input = multiply(rate.Input, *raw.LongContextInputCostMultiplier)
					long.Output = multiply(rate.Output, *raw.LongContextOutputCostMultiplier)
					long.CacheRead = multiply(rate.CacheRead, *raw.LongContextInputCostMultiplier)
					long.CacheWrite30m = multiply(rate.CacheWrite30m, *raw.LongContextInputCostMultiplier)
					long.CacheWrite12h = multiply(rate.CacheWrite12h, *raw.LongContextInputCostMultiplier)
					rates = append(rates, long)
				} else {
					rates = append(rates, rate)
				}
			}
		}
		if raw.InputCostPerImageToken != nil || raw.OutputCostPerImageToken != nil {
			rates = append(rates, PlatformPriceRate{Tier: "standard", Context: "all", Modality: "image", Input: scale(raw.InputCostPerImageToken), Output: scale(raw.OutputCostPerImageToken), CacheRead: scale(raw.CacheReadInputImageTokenCost)})
		}
		if openAIModelSupportsUltrafast(model) {
			hasUltrafast := false
			for _, rate := range rates {
				hasUltrafast = hasUltrafast || rate.Tier == "ultrafast"
			}
			if !hasUltrafast {
				end := openAIUltrafastPromotionEnd()
				before, after := openAIUltrafastMultiplier(model, end.Add(-time.Nanosecond)), openAIUltrafastMultiplier(model, end)
				for _, standard := range rates {
					if standard.Tier != "standard" {
						continue
					}
					makeRate := func(factor float64) PlatformPriceRate {
						rate := standard
						rate.Tier = "ultrafast"
						for _, cell := range []**float64{&rate.Input, &rate.Output, &rate.CacheRead, &rate.CacheWrite30m, &rate.CacheWrite12h} {
							if *cell != nil {
								value := **cell * factor
								*cell = &value
							}
						}
						return rate
					}
					regular := makeRate(after)
					if before != after {
						promotional := makeRate(before)
						promotional.EffectiveUntil = &end
						regular.EffectiveFrom = &end
						rates = append(rates, promotional)
					}
					rates = append(rates, regular)
				}
			}
		}
		if len(rates) == 0 {
			continue
		}
		encoded, err := json.Marshal(struct {
			Catalog string
			Rates   []PlatformPriceRate
		}{version, rates})
		if err != nil {
			panic(err)
		}
		result[model] = PlatformModelPrice{Model: model, Kind: kind, Source: "upstream_builtin", Version: pricingDocumentVersion(encoded), Rates: rates}
	}
	return result
}
