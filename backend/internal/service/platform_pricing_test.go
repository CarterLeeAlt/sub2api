package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// Representative official shapes, including unsupported cells and future prices.
const officialPricingFixture = `# Pricing
Flagship models
Prices per 1M tokens.
Standard
### Standard pricing data
| Model | Short context input | Short context output | Short context cached input | Short context 30m write | Short context 12h write | Long context input | Long context output | Long context cached input | Long context 30m write | Long context 12h write |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| gpt-6-astra | $10.00 | $50.00 | $1.00 | $12.50 | $25.00 | $20.00 | $75.00 | $2.00 | $25.00 | $50.00 |

| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-5-pro | $15.00 | $120.00 | - |
Short context: ≤272K input tokens. Long context: >272K input tokens.
For GPT-6.2 Astra and GPT-6.2 Sol, Ultrafast costs 3 times the Standard rate through February 28, 2027, and 6 times the Standard rate starting March 1, 2027 (Pacific time).
### Ultrafast promotion pricing data
| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-6.2-astra | $24.00 | $120.00 | $1.20 |
### Ultrafast list pricing data
| Model | Input | Output | Cached input |
| --- | --- | --- | --- |
| gpt-6.2-astra | $48.00 | $240.00 | $2.40 |
Multimodal models
Images
Standard
### Grouped Pricing Table data
| Model | Modality | Input | Output | Cached input |
| --- | --- | --- | --- | --- |
| gpt-image-2.5-sunburst | Image | $8.00 | $30.00 | $2.00 |
| gpt-image-2.5-sunburst | Text | $5.00 | - | $1.25 |
Cached input rates for GPT Image 2 and GPT-Image-2.5 only apply to images generated with the Responses API.
Specialized models
Standard
| Category | Model | Input | Output | Cached input | 30m write | 12h write |
| --- | --- | --- | --- | --- | --- | --- |
| Moderation | omni-moderation-latest | Free | - | - | - | - |
Fine-tuning
Standard
| Model | Training | Input | Output | Cached input |
| --- | --- | --- | --- | --- |
| gpt-6-astra | $99 | $99 | $99 | $99 |
`

func TestOfficialPricingRulesAndUnits(t *testing.T) {
	models, notes, err := parseOpenAIOfficialPricing([]byte(officialPricingFixture))
	require.NoError(t, err)
	short, long := models["gpt-6-astra"].Rates[0], models["gpt-6-astra"].Rates[1]
	require.Equal(t, 10.0, *short.Input)
	require.Equal(t, 50.0, *short.Output)
	require.Equal(t, 272000, long.ContextThresholdTokens)
	require.Equal(t, 75.0, *long.Output)
	require.Equal(t, 50.0, *long.CacheWrite12h)
	require.Nil(t, models["gpt-5-pro"].Rates[0].CacheRead)
	require.Equal(t, 0.0, *models["omni-moderation-latest"].Rates[0].Input)
	image := models["gpt-image-2.5-sunburst"].Rates
	require.Equal(t, 8.0, *image[0].Input)
	require.Equal(t, 5.0, *image[1].Input)
	require.Nil(t, image[1].Output)
	require.Equal(t, []string{"/v1/responses"}, image[0].CacheReadEndpoints)
	promo := models["gpt-6.2-astra"].Rates
	require.Equal(t, "2027-03-01T08:00:00Z", promo[0].EffectiveUntil.UTC().Format(time.RFC3339))
	require.Equal(t, promo[0].EffectiveUntil, promo[1].EffectiveFrom)
	require.Equal(t, 24.0, *promo[0].Input)
	require.Equal(t, 48.0, *promo[1].Input)
	require.GreaterOrEqual(t, len(notes), 3)
}

func TestOfficialPricingRejectsIncompleteOrChangedDocuments(t *testing.T) {
	for name, body := range map[string]string{
		"html":       "<html>Access denied</html>",
		"negative":   strings.Replace(officialPricingFixture, "$10.00", "$-10", 1),
		"nan":        strings.Replace(officialPricingFixture, "$10.00", "$NaN", 1),
		"infinity":   strings.Replace(officialPricingFixture, "$10.00", "$Inf", 1),
		"currency":   strings.Replace(officialPricingFixture, "$10.00", "€10", 1),
		"unit":       strings.ReplaceAll(officialPricingFixture, "Prices per 1M tokens.", "Prices per 1K tokens."),
		"column":     strings.Replace(officialPricingFixture, "Short context input |", "Input price |", 1),
		"no_images":  strings.Split(officialPricingFixture, "Multimodal models")[0],
		"boundary":   strings.ReplaceAll(officialPricingFixture, "≤272K", "≤300K"),
		"promotion":  strings.ReplaceAll(officialPricingFixture, "Pacific time", "unknown time"),
		"cache_rule": strings.ReplaceAll(officialPricingFixture, "only apply to", "never apply to"),
		"duplicate":  strings.Replace(officialPricingFixture, "| gpt-5-pro | $15.00 | $120.00 | - |", "| gpt-5-pro | $15.00 | $120.00 | - |\n| gpt-5-pro | $15.00 | $120.00 | - |", 1),
	} {
		t.Run(name, func(t *testing.T) { _, _, err := parseOpenAIOfficialPricing([]byte(body)); require.Error(t, err) })
	}
}

type officialPriceFetcherFunc func(context.Context, string) (OfficialPricingDocument, error)

func (f officialPriceFetcherFunc) FetchOfficialPricing(ctx context.Context, etag string) (OfficialPricingDocument, error) {
	return f(ctx, etag)
}

func TestPlatformPricingBackgroundProbePreservesViewAndManualRefresh(t *testing.T) {
	logs, restore := captureStructuredLog(t)
	defer restore()
	now := time.Now()
	remote := &pricingProbeTestRemote{}
	s := newStartupPricingService(t, remote)
	s.egress.now = func() time.Time { return now }
	var calls int
	fetchErr := context.DeadlineExceeded
	doc := OfficialPricingDocument{Body: []byte(officialPricingFixture), ETag: `"one"`}
	s.openAIPrices.fetcher = officialPriceFetcherFunc(func(context.Context, string) (OfficialPricingDocument, error) {
		calls++
		return doc, fetchErr
	})
	check := func() { s.checkOpenAIPriceCatalog(t.Context()) }
	check()
	failedView, err := s.PlatformPricing("openai", "gpt-6-astra")
	require.NoError(t, err)
	require.Equal(t, "error", failedView.Status)
	require.Equal(t, 1, calls)
	require.True(t, logs.ContainsMessageAtLevel("egress_probe_failed", "warn"))

	// The official fault must not block the configured remote hash source.
	require.NoError(t, s.loadPricingData(s.getPricingFilePath()))
	remote.hash = s.localHash
	require.NoError(t, s.syncWithRemote())
	require.Equal(t, 1, remote.hashCalls)
	require.Zero(t, remote.downloads)
	check()
	view, err := s.PlatformPricing("openai", "gpt-6-astra")
	require.NoError(t, err)
	require.Equal(t, failedView.CheckedAt, view.CheckedAt)
	require.Equal(t, 1, calls)

	fetchErr = nil
	require.NoError(t, s.RefreshPlatformPricing(t.Context(), "openai"))
	require.Equal(t, 2, calls)
	check()
	require.Equal(t, 2, calls)
	now = now.Add(10 * time.Minute)
	doc.Body = []byte("not a pricing document")
	check()
	require.Equal(t, 3, calls)
	require.True(t, logs.ContainsMessageAtLevel("egress_probe_recovered", "info"))
	require.True(t, logs.ContainsMessage("OpenAI official update failed"), "parse errors retain the existing log")
	doc = OfficialPricingDocument{NotModified: true}
	check()
	view, err = s.PlatformPricing("openai", "gpt-6-astra")
	require.NoError(t, err)
	require.Equal(t, 4, calls)
	require.Equal(t, "ok", view.Status)
	require.Equal(t, "openai_official", view.Models[0].Source)
}

func TestPlatformPricingRefreshRecoveryAndIsolation(t *testing.T) {
	dir := t.TempDir()
	s := NewPricingService(&config.Config{Pricing: config.PricingConfig{DataDir: dir}}, nil)
	c := s.openAIPrices
	c.fetcher = officialPriceFetcherFunc(func(_ context.Context, etag string) (OfficialPricingDocument, error) {
		require.Empty(t, etag)
		return OfficialPricingDocument{Body: []byte(officialPricingFixture), ETag: `"one"`}, nil
	})
	require.NoError(t, s.RefreshPlatformPricing(context.Background(), "openai"))
	view, err := s.PlatformPricing("openai", "gpt-6-astra")
	require.NoError(t, err)
	require.Equal(t, "openai_official", view.Models[0].Source)
	require.Equal(t, 10.0, *view.Models[0].Rates[0].Input)
	require.NotEmpty(t, view.Models[0].Version)
	version, updated := view.Version, view.UpdatedAt
	_, err = s.PlatformPricing("anthropic", "gpt-6-astra")
	require.Error(t, err)
	require.Error(t, s.RefreshPlatformPricing(context.Background(), "anthropic"))
	unknown, _ := s.PlatformPricing("openai", "gpt-6-astra-made-up")
	require.Equal(t, "unpriced", unknown.Models[0].Source)
	require.Empty(t, unknown.Models[0].Rates)
	// No field-level supplementation: official pro cache price stays unavailable.
	pro, _ := s.PlatformPricing("openai", "gpt-5-pro")
	require.Nil(t, pro.Models[0].Rates[0].CacheRead)
	fallback, _ := s.PlatformPricing("openai", "gpt-6.1-terra")
	require.Equal(t, "upstream_builtin", fallback.Models[0].Source)
	require.Equal(t, "model_not_in_official_catalog", fallback.Models[0].FallbackReason)
	require.Equal(t, 272000, fallback.Models[0].Rates[0].ContextThresholdTokens)
	require.Equal(t, 2.0, *fallback.Models[0].Rates[1].Input)
	require.Equal(t, 7.5, *fallback.Models[0].Rates[1].Output)
	require.Equal(t, "fast", fallback.Models[0].Rates[2].Tier)
	for _, failure := range []bool{false, true} {
		c.fetcher = officialPriceFetcherFunc(func(_ context.Context, etag string) (OfficialPricingDocument, error) {
			require.Equal(t, `"one"`, etag)
			if failure {
				return OfficialPricingDocument{Body: []byte("<html>error</html>")}, nil
			}
			return OfficialPricingDocument{NotModified: true}, nil
		})
		err = c.refresh(context.Background())
		if failure {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		view, _ = s.PlatformPricing("openai", "gpt-6-astra")
		require.Equal(t, version, view.Version)
		require.Equal(t, updated, view.UpdatedAt)
		require.Equal(t, "openai_official", view.Models[0].Source)
	}
	require.Equal(t, "error", view.Status)
	restarted := newPlatformPriceCatalog(dir, nil)
	restarted.restore()
	require.Equal(t, version, restarted.snapshot.Version)
	require.Equal(t, 10.0, *restarted.models["gpt-6-astra"].Rates[0].Input)
	// A storage failure cannot advance the current snapshot.
	c.fetcher = officialPriceFetcherFunc(func(context.Context, string) (OfficialPricingDocument, error) {
		return OfficialPricingDocument{Body: []byte(strings.Replace(officialPricingFixture, "$10.00", "$11.00", 1))}, nil
	})
	c.path = filepath.Join(dir, "is-a-file", "openai.json")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "is-a-file"), []byte("block"), 0600))
	require.Error(t, c.refresh(context.Background()))
	require.Equal(t, version, c.snapshot.Version)
	c.path = filepath.Join(dir, "platform-pricing", "openai.json")
	require.NoError(t, c.refresh(context.Background()))
	require.NotEqual(t, version, c.snapshot.Version)
	require.Equal(t, 11.0, *c.models["gpt-6-astra"].Rates[0].Input)
}

func TestPlatformPricingNoCacheCorruptCacheAndCancellation(t *testing.T) {
	s := NewPricingService(&config.Config{Pricing: config.PricingConfig{DataDir: t.TempDir()}}, nil)
	view, _ := s.PlatformPricing("openai", "gpt-6.1-terra")
	require.Equal(t, "upstream_builtin", view.Models[0].Source)
	require.Equal(t, "official_catalog_unavailable", view.Models[0].FallbackReason)
	c := s.openAIPrices
	for _, data := range []string{"{", `{"document":"tampered","version":"wrong"}`} {
		require.NoError(t, os.MkdirAll(filepath.Dir(c.path), 0755))
		require.NoError(t, os.WriteFile(c.path, []byte(data), 0600))
		c.restore()
		require.NotEmpty(t, c.lastError)
		require.Empty(t, c.models)
	}
	c.fetcher = officialPriceFetcherFunc(func(context.Context, string) (OfficialPricingDocument, error) {
		return OfficialPricingDocument{NotModified: true}, nil
	})
	require.ErrorContains(t, c.refresh(context.Background()), "without a cached")
	started := make(chan struct{})
	c.fetcher = officialPriceFetcherFunc(func(ctx context.Context, _ string) (OfficialPricingDocument, error) {
		close(started)
		<-ctx.Done()
		return OfficialPricingDocument{}, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.refresh(ctx) }()
	<-started
	require.ErrorIs(t, c.refresh(context.Background()), ErrOfficialPricingBusy)
	view, _ = s.PlatformPricing("openai", "")
	require.Equal(t, "updating", view.Status)
	cancel()
	require.True(t, errors.Is(<-done, context.Canceled))
	require.False(t, c.updating)
}

// Use the complete archived response by default; an independent download can
// additionally be verified by setting OPENAI_PRICING_DOCUMENT.
func TestOfficialPricingDownloadedDocument(t *testing.T) {
	path := os.Getenv("OPENAI_PRICING_DOCUMENT")
	body := readOfficialPricingDocumentFixture(t)
	if path != "" {
		var err error
		body, err = os.ReadFile(path)
		require.NoError(t, err)
	}
	models, notes, err := parseOpenAIOfficialPricing(body)
	require.NoError(t, err)
	require.Equal(t, 10.0, *models["gpt-6-astra"].Rates[0].Input)
	require.Equal(t, 50.0, *models["gpt-6-astra"].Rates[0].Output)
	require.Equal(t, 1.0, *models["gpt-6-astra"].Rates[0].CacheRead)
	require.Equal(t, 2.0, *models["gpt-6.2-sol"].Rates[0].Input)
	require.Equal(t, 30.0, *models["gpt-image-2.5-sunburst"].Rates[0].Output)
	require.Equal(t, 1.25, *models["gpt-image-2.5-sunburst"].Rates[1].CacheRead)
	require.NotContains(t, models, "tts-1")
	count := 0
	for _, model := range models {
		count += len(model.Rates)
	}
	t.Logf("official document: %d models, %d rates, %d applicability notes", len(models), count, len(notes))
}

func TestPlatformPricingSchedulerWithoutThirdPartySync(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := NewPricingService(&config.Config{Pricing: config.PricingConfig{DataDir: dir}}, nil)
		calls := 0
		s.openAIPrices.fetcher = officialPriceFetcherFunc(func(context.Context, string) (OfficialPricingDocument, error) {
			calls++
			return OfficialPricingDocument{Body: []byte(officialPricingFixture)}, nil
		})
		s.startOpenAIPriceCatalog()
		synctest.Wait()
		require.Equal(t, 1, calls)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		require.Equal(t, 2, calls)
		s.Stop()
		time.Sleep(10 * time.Minute)
		require.Equal(t, 2, calls)
	})
}

func TestPlatformPricingParseErrorLogDeduplicationAndHeartbeat(t *testing.T) {
	logs, restore := captureStructuredLog(t)
	defer restore()

	now := time.Date(2026, time.December, 12, 2, 59, 0, 0, time.UTC)
	s := newStartupPricingService(t, &pricingProbeTestRemote{})
	s.egress.now = func() time.Time { return now }

	doc := OfficialPricingDocument{Body: []byte(officialPricingFixture), ETag: `"good"`}
	s.openAIPrices.fetcher = officialPriceFetcherFunc(func(context.Context, string) (OfficialPricingDocument, error) {
		return doc, nil
	})
	countLogs := func(substr, level string) int {
		logs.mu.Lock()
		defer logs.mu.Unlock()
		wantLevel := strings.ToLower(strings.TrimSpace(level))
		n := 0
		for _, ev := range logs.events {
			if ev != nil && strings.ToLower(strings.TrimSpace(ev.Level)) == wantLevel && strings.Contains(ev.Message, substr) {
				n++
			}
		}
		return n
	}

	totalLogs := func() int {
		logs.mu.Lock()
		defer logs.mu.Unlock()
		return len(logs.events)
	}

	// Seed a valid active snapshot first.
	s.checkOpenAIPriceCatalog(t.Context())
	view, err := s.PlatformPricing("openai", "gpt-6-astra")
	require.NoError(t, err)
	require.Equal(t, "ok", view.Status)
	activeVersion := view.Version

	// First parse failure logs immediately.
	now = now.Add(10 * time.Minute)
	doc = OfficialPricingDocument{Body: []byte("broken pricing doc A"), ETag: `"bad-a"`}
	s.checkOpenAIPriceCatalog(t.Context())
	require.Equal(t, 1, countLogs("OpenAI official update failed", "error"))
	eventsAfterFirstFail := totalLogs()
	view, err = s.PlatformPricing("openai", "gpt-6-astra")
	require.NoError(t, err)
	require.Equal(t, "error", view.Status)
	require.Equal(t, activeVersion, view.Version)
	firstCheckedAt := *view.CheckedAt

	// Repeated identical parse failures before 6h are suppressed across all log levels while checked_at keeps advancing.
	now = now.Add(10 * time.Minute)
	s.checkOpenAIPriceCatalog(t.Context())
	now = now.Add(5*time.Hour + 40*time.Minute)
	s.checkOpenAIPriceCatalog(t.Context())
	require.Equal(t, eventsAfterFirstFail, totalLogs(), "suppressed checks must not emit logs at any level")
	view, err = s.PlatformPricing("openai", "gpt-6-astra")
	require.NoError(t, err)
	require.True(t, view.CheckedAt.After(firstCheckedAt))

	// At 6h since last log, emit one heartbeat summary with rejected parse count and active snapshot age.
	now = now.Add(10 * time.Minute)
	s.checkOpenAIPriceCatalog(t.Context())
	require.Equal(t, 1, countLogs("OpenAI official update still failed (4 rejected parses over 6h0m0s, active snapshot age 6h10m0s)", "error"))
	eventsAfterHeartbeat := totalLogs()

	// Further identical failures within the next 6h window are suppressed again.
	now = now.Add(10 * time.Minute)
	s.checkOpenAIPriceCatalog(t.Context())
	require.Equal(t, eventsAfterHeartbeat, totalLogs(), "post-heartbeat suppressed checks must not emit logs at any level")

	// A different broken candidate document logs immediately as a new failure.
	now = now.Add(10 * time.Minute)
	doc = OfficialPricingDocument{Body: []byte("broken pricing doc B"), ETag: `"bad-b"`}
	s.checkOpenAIPriceCatalog(t.Context())
	require.Equal(t, 2, countLogs("OpenAI official update failed", "error"))

	// Recovery clears parse-failure state and emits one info-level recovery log.
	now = now.Add(10 * time.Minute)
	doc = OfficialPricingDocument{Body: readOfficialPricingDocument20261213Fixture(t), ETag: `"fixed"`}
	s.checkOpenAIPriceCatalog(t.Context())
	require.Equal(t, 1, countLogs("OpenAI official update recovered after 1 rejected parses over 10m0s", "info"))
	require.Equal(t, 0, countLogs("OpenAI official update recovered", "error"))
	view, err = s.PlatformPricing("openai", "gpt-6.3-astra")
	require.NoError(t, err)
	require.Equal(t, "ok", view.Status)
	require.Equal(t, "openai_official", view.Models[0].Source)

	// Heartbeat without any active snapshot explicitly notes no active snapshot.
	noSnap := newStartupPricingService(t, &pricingProbeTestRemote{})
	noSnapNow := time.Date(2026, time.December, 12, 3, 0, 0, 0, time.UTC)
	noSnap.egress.now = func() time.Time { return noSnapNow }
	noSnap.openAIPrices.fetcher = officialPriceFetcherFunc(func(context.Context, string) (OfficialPricingDocument, error) {
		return OfficialPricingDocument{Body: []byte("still broken")}, nil
	})
	noSnap.checkOpenAIPriceCatalog(t.Context())
	noSnapNow = noSnapNow.Add(6 * time.Hour)
	noSnap.checkOpenAIPriceCatalog(t.Context())
	require.Equal(t, 1, countLogs("no active snapshot", "error"))
}
