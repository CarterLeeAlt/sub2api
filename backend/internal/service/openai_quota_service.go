package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/imroc/req/v3"
	"golang.org/x/sync/singleflight"
)

// ErrSparkShadowResetNotSupported is returned when ResetCredit is called on a
// spark shadow account. Shadow accounts do not hold credentials of their own;
// the caller must reset the parent account directly. It is a structured
// infraerrors value so the handler maps it to 409 Conflict (not a bare 500);
// errors.Is still matches it by identity since ResetCredit returns this var.
var ErrSparkShadowResetNotSupported = infraerrors.New(http.StatusConflict, "SPARK_SHADOW_RESET_NOT_SUPPORTED", "spark shadow account does not support credit reset; reset the parent account")

// ErrOpenAIPATResetCreditsDisabled is returned when a Codex PAT account
// attempts reset-credit access while the global PAT switch is disabled.
var ErrOpenAIPATResetCreditsDisabled = infraerrors.New(http.StatusForbidden, "OPENAI_QUOTA_PAT_RESET_CREDITS_DISABLED", "Codex personal access token reset credits are disabled")

// Endpoints used by the OpenAI/ChatGPT/Codex quota query and reset feature.
const (
	chatGPTUsageURL                   = "https://chatgpt.com/backend-api/wham/usage"
	chatGPTRateLimitCreditsURL        = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	chatGPTRateLimitResetURL          = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"
	openaiQuotaUpstreamTimeout        = 20 * time.Second
	openaiQuotaSharedFetchTimeout     = 2*openaiQuotaUpstreamTimeout + 5*time.Second
	openaiQuotaCoalesceTTL            = 15 * time.Second
	openaiQuotaCacheMaxEntries        = 1024
	openaiQuotaResetCreditReuseWindow = 10 * time.Minute
	openaiQuotaResetCreditsKey        = "codex_reset_credit_snapshot"
	openaiQuotaCreditsKey             = "codex_credits_snapshot"
)

// OpenAIQuotaClientFactory builds a per-account isolated standard Go TLS HTTP/2
// client for ChatGPT/Codex WHAM quota endpoints (without browser impersonation
// or shared cookies).
type OpenAIQuotaClientFactory func(accountID int64, proxyURL string) (*req.Client, error)

type cachedOpenAIQuotaWindows struct {
	usage      *OpenAIQuotaUsage
	tokenHash  string
	resetGen   uint64
	observedAt time.Time
	fetchedAt  time.Time
}

type cachedOpenAIResetCreditDetails struct {
	details    *openAIRateLimitResetCreditDetails
	tokenHash  string
	resetGen   uint64
	observedAt time.Time
	fetchedAt  time.Time
}

type resetCreditDetailsFetchResult struct {
	details    *openAIRateLimitResetCreditDetails
	observedAt time.Time
	err        error
}

// OpenAIRateLimitWindow describes a single rate-limit window returned by
// /wham/usage. The upstream returns an explicit `null` window when the slot
// is unused, so consumers should treat a nil pointer as "no data".
type OpenAIRateLimitWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"`
	usedPercentMissing bool
}

func (w *OpenAIRateLimitWindow) UnmarshalJSON(data []byte) error {
	type rateLimitWindow OpenAIRateLimitWindow
	var decoded struct {
		rateLimitWindow
		UsedPercent *float64 `json:"used_percent"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*w = OpenAIRateLimitWindow(decoded.rateLimitWindow)
	w.usedPercentMissing = decoded.UsedPercent == nil
	if decoded.UsedPercent != nil {
		w.UsedPercent = *decoded.UsedPercent
	}
	return nil
}

// OpenAIRateLimit is a rate-limit envelope (primary + optional secondary window).
type OpenAIRateLimit struct {
	Allowed         bool                   `json:"allowed"`
	LimitReached    bool                   `json:"limit_reached"`
	PrimaryWindow   *OpenAIRateLimitWindow `json:"primary_window,omitempty"`
	SecondaryWindow *OpenAIRateLimitWindow `json:"secondary_window,omitempty"`
}

// OpenAIAdditionalRateLimit describes a per-feature rate limit (e.g. Codex Spark).
type OpenAIAdditionalRateLimit struct {
	LimitName      string           `json:"limit_name"`
	MeteredFeature string           `json:"metered_feature"`
	RateLimit      *OpenAIRateLimit `json:"rate_limit,omitempty"`
}

// OpenAIRateLimitResetCreditDetail is the sanitized metadata surfaced for one
// available reset credit. Do not add upstream ids or tokens here.
type OpenAIRateLimitResetCreditDetail struct {
	ExpiresAt string `json:"expires_at,omitempty"`
}

// OpenAIRateLimitResetCredits captures the "available_count" surfaced for the
// rate_limit_reset_credit grant type, which the reset action consumes.
type OpenAIRateLimitResetCredits struct {
	AvailableCount int                                `json:"available_count"`
	Credits        []OpenAIRateLimitResetCreditDetail `json:"credits,omitempty"`
}

// OpenAIResetCreditSnapshot is persisted in accounts.extra. FetchedAt is an
// RFC3339Nano response-completion timestamp used as the independent CAS token.
// Incomplete marks count-only fallback snapshots written when the detail
// endpoint failed so background sweeps do not reuse them as verified details.
type OpenAIResetCreditSnapshot struct {
	AvailableCount int                                `json:"available_count"`
	Credits        []OpenAIRateLimitResetCreditDetail `json:"credits,omitempty"`
	FetchedAt      string                             `json:"fetched_at"`
	Incomplete     bool                               `json:"incomplete,omitempty"`
}

// OpenAICredits is the spendable Codex credit balance from /wham/usage.
// It is separate from reset credits. Upstream represents the balance as a
// nullable decimal string; keep that representation to preserve precision.
// Source: Codex 41ece455b7fa, codex-backend-openapi-models/src/models/credit_status_details.rs.
type OpenAICredits struct {
	HasCredits bool    `json:"has_credits"`
	Unlimited  bool    `json:"unlimited"`
	Balance    *string `json:"balance"`
}

type openAICreditsSnapshot struct {
	Credits   *OpenAICredits `json:"credits"`
	FetchedAt int64          `json:"fetched_at"`
}

// OpenAIQuotaUsage is the typed projection of /wham/usage we expose to the UI.
// Fields not relevant to the quota card are intentionally omitted to keep the
// surface narrow; full upstream payload preservation is unnecessary.
type OpenAIQuotaUsage struct {
	queryIdentity          *Account
	windowsObservedAt      time.Time
	windowsQueryStartedAt  time.Time
	creditRedeemedAt       string
	creditWindowsReset     int
	creditResetWindows     string
	weeklyIdentity         string
	cacheIdentity          string
	workspaceMatched       *bool
	memberMatched          *bool
	resetGen               uint64
	resetCreditsReused     bool
	resetCreditsIncomplete bool
	resetCreditsObservedAt time.Time
	Warning                *OpenAIUpstreamHealth        `json:"warning,omitempty"`
	UserID                 string                       `json:"user_id,omitempty"`
	AccountID              string                       `json:"account_id,omitempty"`
	Email                  string                       `json:"email,omitempty"`
	PlanType               string                       `json:"plan_type,omitempty"`
	RateLimit              *OpenAIRateLimit             `json:"rate_limit,omitempty"`
	RateLimitPresent       bool                         `json:"-"`
	AdditionalRateLimits   []OpenAIAdditionalRateLimit  `json:"additional_rate_limits,omitempty"`
	RateLimitResetCredits  *OpenAIRateLimitResetCredits `json:"rate_limit_reset_credits,omitempty"`
	Credits                *OpenAICredits               `json:"credits,omitempty"`
	FetchedAt              int64                        `json:"fetched_at"`
}

// openAIQuotaUsageWire keeps upstream field-presence decoding private to the
// /wham/usage boundary. OpenAIQuotaUsage is embedded in public response DTOs,
// so attaching UnmarshalJSON directly to it would consume sibling fields such
// as cache_persisted when clients decode those outer responses.
type openAIQuotaUsageWire struct {
	Usage OpenAIQuotaUsage
}

func (w *openAIQuotaUsageWire) UnmarshalJSON(data []byte) error {
	type openAIQuotaUsageAlias OpenAIQuotaUsage
	var decoded openAIQuotaUsageAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	_, decoded.RateLimitPresent = fields["rate_limit"]
	w.Usage = OpenAIQuotaUsage(decoded)
	return nil
}

// OpenAIQuotaResetCredit captures the redeemed credit metadata returned by the
// reset endpoint.
type OpenAIQuotaResetCredit struct {
	ID              string `json:"id,omitempty"`
	ResetType       string `json:"reset_type,omitempty"`
	Status          string `json:"status,omitempty"`
	GrantedAt       string `json:"granted_at,omitempty"`
	ExpiresAt       string `json:"expires_at,omitempty"`
	RedeemStartedAt string `json:"redeem_started_at,omitempty"`
	RedeemedAt      string `json:"redeemed_at,omitempty"`
}

// OpenAIQuotaResetResult is the typed projection of /wham/rate-limit-reset-credits/consume.
// The inner Credit also carries `redeemed_at` (RFC3339 string); we deliberately do
// NOT add a top-level redeemed_at to avoid ambiguity with the nested field.
type OpenAIQuotaResetResult struct {
	memberIdentity  string
	requestIdentity *Account
	resetWindows    string
	Replayed        bool                    `json:"replayed,omitempty"`
	Code            string                  `json:"code"`
	Credit          *OpenAIQuotaResetCredit `json:"credit,omitempty"`
	WindowsReset    int                     `json:"windows_reset"`
}

// OpenAIQuotaService queries and consumes ChatGPT/Codex rate-limit reset credits
// for OpenAI OAuth accounts. Production injects a per-account Go TLS HTTP/2
// quotaClientFactory aligned with the main Codex CLI inference transport.
type OpenAIQuotaService struct {
	accountRepo          AccountRepository
	proxyRepo            ProxyRepository
	tokenProvider        *OpenAITokenProvider
	privacyClientFactory PrivacyClientFactory
	quotaClientFactory   OpenAIQuotaClientFactory
	referralClient       OpenAIReferralClient
	agentIdentityTaskMu  sync.Mutex
	agentIdentityWS      agentIdentityWSConnectionInvalidator
	// codexPATResetCreditsEnabled 读取全局 PAT 重置额度开关；nil 视为关闭。
	codexPATResetCreditsEnabled func(context.Context) bool
	resetIdempotency            *IdempotencyCoordinator
	resetLocks                  LeaderLockCache
	windowsFetchGroup           singleflight.Group
	creditsFetchGroup           singleflight.Group
	usageCacheMu                sync.Mutex
	windowsCache                map[string]cachedOpenAIQuotaWindows
	creditsCache                map[string]cachedOpenAIResetCreditDetails
	nextResetGen                uint64
	resetGen                    map[string]uint64
	lastResetAt                 map[string]time.Time
}

// NewOpenAIQuotaService constructs a quota service. token provider is required —
// it ensures we always invoke upstream with a valid (refreshed-if-needed)
// access_token, sharing the same refresh/locking machinery used by the gateway.
func NewOpenAIQuotaService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	tokenProvider *OpenAITokenProvider,
	privacyClientFactory PrivacyClientFactory,
	referralClient OpenAIReferralClient,
) *OpenAIQuotaService {
	return &OpenAIQuotaService{
		accountRepo:          accountRepo,
		proxyRepo:            proxyRepo,
		tokenProvider:        tokenProvider,
		privacyClientFactory: privacyClientFactory,
		referralClient:       referralClient,
	}
}

// SetQuotaClientFactory injects the per-account Go TLS HTTP/2 client factory
// used for /wham/* quota endpoints. When unset (e.g. unit tests), calls fall
// back to privacyClientFactory.
func (s *OpenAIQuotaService) SetQuotaClientFactory(factory OpenAIQuotaClientFactory) {
	if s != nil {
		s.quotaClientFactory = factory
	}
}

func (s *OpenAIQuotaService) buildQuotaHTTPClient(accountID int64, proxyURL string) (*req.Client, error) {
	if s.quotaClientFactory != nil {
		return s.quotaClientFactory(accountID, proxyURL)
	}
	if s.privacyClientFactory == nil {
		return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_NOT_CONFIGURED", "openai quota service is not configured")
	}
	return s.privacyClientFactory(proxyURL)
}

// SetCodexPATResetCreditsEnabled injects the global PAT reset-credit capability
// reader. A nil reader keeps the feature disabled for PAT accounts.
func (s *OpenAIQuotaService) SetCodexPATResetCreditsEnabled(reader func(context.Context) bool) {
	if s != nil {
		s.codexPATResetCreditsEnabled = reader
	}
}

// QueryUsage fetches the latest rate-limit/usage snapshot (including fresh
// reset-credit details) for the given OpenAI OAuth account, bypassing short-TTL
// coalescing so manual refreshes and post-reset reads always see live state.
func (s *OpenAIQuotaService) QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsageWithOptions(ctx, accountID, true, true, false)
}

// QueryUsageBackground fetches the latest WHAM usage windows for automated
// background sweeps: it coalesces concurrent/sub-15s reads and reuses the
// persisted reset-credit snapshot when refreshed within the last 10 minutes.
func (s *OpenAIQuotaService) QueryUsageBackground(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	attempt, _ := ctx.Value(quotaSnapshotEgressKey{}).(egressProbeAttempt)
	// A probe observes the exit with a single live WHAM request.
	return s.queryUsageWithOptions(ctx, accountID, !attempt.probe, attempt.probe, true)
}

// QueryUsageWindows fetches the authoritative Codex usage windows without the
// additional reset-credit request. Account usage refreshes call this lighter
// variant because they only need window presence and utilization.
func (s *OpenAIQuotaService) QueryUsageWindows(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsageWithOptions(ctx, accountID, false, false, false)
}

// QueryUsageWindowsFresh fetches live Codex usage windows without reset-credit
// details, bypassing the 15s coalesce cache for explicit force refreshes.
func (s *OpenAIQuotaService) QueryUsageWindowsFresh(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsageWithOptions(ctx, accountID, false, true, false)
}

func cloneOpenAIRateLimit(src *OpenAIRateLimit) *OpenAIRateLimit {
	if src == nil {
		return nil
	}
	cp := *src
	if src.PrimaryWindow != nil {
		w := *src.PrimaryWindow
		cp.PrimaryWindow = &w
	}
	if src.SecondaryWindow != nil {
		w := *src.SecondaryWindow
		cp.SecondaryWindow = &w
	}
	return &cp
}

func cloneOpenAIQuotaUsage(src *OpenAIQuotaUsage) *OpenAIQuotaUsage {
	if src == nil {
		return nil
	}
	cp := *src
	if src.workspaceMatched != nil {
		v := *src.workspaceMatched
		cp.workspaceMatched = &v
	}
	if src.memberMatched != nil {
		v := *src.memberMatched
		cp.memberMatched = &v
	}
	if src.Warning != nil {
		w := *src.Warning
		cp.Warning = &w
	}
	cp.RateLimit = cloneOpenAIRateLimit(src.RateLimit)
	if len(src.AdditionalRateLimits) > 0 {
		cp.AdditionalRateLimits = make([]OpenAIAdditionalRateLimit, len(src.AdditionalRateLimits))
		for i, item := range src.AdditionalRateLimits {
			item.RateLimit = cloneOpenAIRateLimit(item.RateLimit)
			cp.AdditionalRateLimits[i] = item
		}
	}
	if src.RateLimitResetCredits != nil {
		rc := *src.RateLimitResetCredits
		if len(src.RateLimitResetCredits.Credits) > 0 {
			rc.Credits = append([]OpenAIRateLimitResetCreditDetail(nil), src.RateLimitResetCredits.Credits...)
		}
		cp.RateLimitResetCredits = &rc
	}
	if src.Credits != nil {
		c := *src.Credits
		if src.Credits.Balance != nil {
			b := *src.Credits.Balance
			c.Balance = &b
		}
		cp.Credits = &c
	}
	return &cp
}

func cloneOpenAIQuotaUsageForCache(src *OpenAIQuotaUsage) *OpenAIQuotaUsage {
	cp := cloneOpenAIQuotaUsage(src)
	if cp != nil {
		cp.queryIdentity = nil
		cp.creditRedeemedAt = ""
		cp.creditWindowsReset = 0
		cp.creditResetWindows = ""
	}
	return cp
}

func cloneOpenAIRateLimitResetCreditDetails(src *openAIRateLimitResetCreditDetails) *openAIRateLimitResetCreditDetails {
	if src == nil {
		return nil
	}
	cp := *src
	cp.manualCredits = nil // The display cache must not supply targets for redemption.
	if src.AvailableCount != nil {
		v := *src.AvailableCount
		cp.AvailableCount = &v
	}
	if len(src.Credits) > 0 {
		cp.Credits = append([]OpenAIRateLimitResetCreditDetail(nil), src.Credits...)
	}
	return &cp
}

func quotaCacheIdentity(identity *Account, chatGPTAccountID string) string {
	if member := weeklyQuotaIdentity(identity, chatGPTAccountID); member != "" {
		return member
	}
	if identity != nil && identity.ID > 0 {
		return fmt.Sprintf("acct:%d", identity.ID)
	}
	return ""
}

func hashOpenAIQuotaAccessToken(accessToken string) string {
	sum := sha256.Sum256([]byte(accessToken))
	return hex.EncodeToString(sum[:16])
}

// quotaReadCredentialKey isolates shared reads without storing the proxy URL.
func quotaReadCredentialKey(identity *Account, tokenHash, proxyURL string) string {
	proxyHash := sha256.Sum256([]byte(proxyURL))
	return fmt.Sprintf("%s|%s|%x", tokenHash, accountEgressKey(identity), proxyHash[:16])
}

func (s *OpenAIQuotaService) currentResetGen(member string) uint64 {
	if member == "" {
		return 0
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	return s.resetGen[member]
}

func (s *OpenAIQuotaService) bumpResetGenAndInvalidate(member string) {
	if member == "" {
		return
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	if s.resetGen == nil {
		s.resetGen = make(map[string]uint64)
	}
	if s.lastResetAt == nil {
		s.lastResetAt = make(map[string]time.Time)
	}
	now := time.Now().UTC()
	s.nextResetGen++
	s.resetGen[member] = s.nextResetGen
	s.lastResetAt[member] = now
	delete(s.windowsCache, member)
	delete(s.creditsCache, member)
	// Prune old reset state only after the reuse window (10m >> 45s max fetch
	// timeout) so no in-flight pre-reset request can collide with pruned keys.
	if len(s.resetGen) > openaiQuotaCacheMaxEntries {
		for k, ts := range s.lastResetAt {
			if k != member && now.Sub(ts) > openaiQuotaResetCreditReuseWindow {
				delete(s.resetGen, k)
				delete(s.lastResetAt, k)
			}
		}
	}
}

// IsResetGenerationCurrent reports whether a quota usage observation was
// captured under the current reset generation for its member identity.
// Callers persisting snapshots to the database check this before writing so
// pre-reset observations cannot overwrite post-reset DB rows.
func (s *OpenAIQuotaService) IsResetGenerationCurrent(usage *OpenAIQuotaUsage) bool {
	if s == nil || usage == nil {
		return true
	}
	key := usage.cacheIdentity
	if key == "" {
		key = usage.weeklyIdentity
	}
	if key == "" {
		return true
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	return s.resetGen[key] == usage.resetGen
}

func (s *OpenAIQuotaService) lastResetTime(member string) time.Time {
	if member == "" {
		return time.Time{}
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	return s.lastResetAt[member]
}

func (s *OpenAIQuotaService) loadCachedQuotaWindows(member, tokenHash string, expectedGen uint64, now time.Time) *OpenAIQuotaUsage {
	if member == "" {
		return nil
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	if s.windowsCache == nil {
		return nil
	}
	entry, ok := s.windowsCache[member]
	if !ok {
		return nil
	}
	if now.Sub(entry.fetchedAt) > openaiQuotaCoalesceTTL {
		delete(s.windowsCache, member)
		return nil
	}
	if entry.resetGen != expectedGen || entry.tokenHash != tokenHash || entry.usage == nil {
		return nil
	}
	return cloneOpenAIQuotaUsage(entry.usage)
}

func (s *OpenAIQuotaService) storeCachedQuotaWindows(member, tokenHash string, capturedGen uint64, usage *OpenAIQuotaUsage, now time.Time) {
	if member == "" || usage == nil {
		return
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	if s.resetGen[member] != capturedGen {
		return
	}
	if s.windowsCache == nil {
		s.windowsCache = make(map[string]cachedOpenAIQuotaWindows)
	}
	if existing, ok := s.windowsCache[member]; ok &&
		existing.resetGen == capturedGen &&
		existing.tokenHash == tokenHash &&
		now.Sub(existing.fetchedAt) <= openaiQuotaCoalesceTTL &&
		!usage.windowsObservedAt.After(existing.observedAt) {
		return
	}
	if len(s.windowsCache) >= openaiQuotaCacheMaxEntries {
		for k, entry := range s.windowsCache {
			if now.Sub(entry.fetchedAt) > openaiQuotaCoalesceTTL {
				delete(s.windowsCache, k)
			}
		}
		if _, exists := s.windowsCache[member]; !exists && len(s.windowsCache) >= openaiQuotaCacheMaxEntries {
			var oldestKey string
			var oldestTime time.Time
			for k, entry := range s.windowsCache {
				if oldestKey == "" || entry.fetchedAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = entry.fetchedAt
				}
			}
			if oldestKey != "" {
				delete(s.windowsCache, oldestKey)
			}
		}
	}
	s.windowsCache[member] = cachedOpenAIQuotaWindows{
		usage:      cloneOpenAIQuotaUsageForCache(usage),
		tokenHash:  tokenHash,
		resetGen:   capturedGen,
		observedAt: usage.windowsObservedAt,
		fetchedAt:  now,
	}
}

func hasExpiredResetCredit(credits []OpenAIRateLimitResetCreditDetail, now time.Time) bool {
	for _, credit := range credits {
		expStr := strings.TrimSpace(credit.ExpiresAt)
		if expStr == "" {
			continue
		}
		expAt, expErr := parseOpenAIResetCreditTimestamp(expStr)
		if expErr != nil || !expAt.After(now) {
			return true
		}
	}
	return false
}

func resetCreditDetailsEffectiveCount(details *openAIRateLimitResetCreditDetails) (int, bool) {
	if details == nil {
		return 0, false
	}
	if details.AvailableCount != nil {
		return *details.AvailableCount, true
	}
	if details.CreditListPresent {
		return details.AvailableCreditCount, true
	}
	return 0, false
}

func (s *OpenAIQuotaService) loadCachedResetCreditDetails(member, tokenHash string, expectedGen uint64, expectedCount *int, now time.Time) (*openAIRateLimitResetCreditDetails, time.Time, bool) {
	if member == "" {
		return nil, time.Time{}, false
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	if s.creditsCache == nil {
		return nil, time.Time{}, false
	}
	entry, ok := s.creditsCache[member]
	if !ok {
		return nil, time.Time{}, false
	}
	if now.Sub(entry.fetchedAt) > openaiQuotaCoalesceTTL {
		delete(s.creditsCache, member)
		return nil, time.Time{}, false
	}
	if entry.resetGen != expectedGen || entry.tokenHash != tokenHash || entry.details == nil {
		return nil, time.Time{}, false
	}
	if hasExpiredResetCredit(entry.details.Credits, now) {
		delete(s.creditsCache, member)
		return nil, time.Time{}, false
	}
	if expectedCount != nil {
		if cachedCount, hasCount := resetCreditDetailsEffectiveCount(entry.details); hasCount && cachedCount != *expectedCount {
			delete(s.creditsCache, member)
			return nil, time.Time{}, false
		}
	}
	return cloneOpenAIRateLimitResetCreditDetails(entry.details), entry.observedAt, true
}

func (s *OpenAIQuotaService) storeCachedResetCreditDetails(member, tokenHash string, capturedGen uint64, details *openAIRateLimitResetCreditDetails, observedAt, now time.Time) {
	if member == "" || details == nil {
		return
	}
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	if s.resetGen[member] != capturedGen {
		return
	}
	if s.creditsCache == nil {
		s.creditsCache = make(map[string]cachedOpenAIResetCreditDetails)
	}
	if existing, ok := s.creditsCache[member]; ok &&
		existing.resetGen == capturedGen &&
		existing.tokenHash == tokenHash &&
		now.Sub(existing.fetchedAt) <= openaiQuotaCoalesceTTL &&
		!observedAt.After(existing.observedAt) {
		return
	}
	if len(s.creditsCache) >= openaiQuotaCacheMaxEntries {
		for k, entry := range s.creditsCache {
			if now.Sub(entry.fetchedAt) > openaiQuotaCoalesceTTL {
				delete(s.creditsCache, k)
			}
		}
		if _, exists := s.creditsCache[member]; !exists && len(s.creditsCache) >= openaiQuotaCacheMaxEntries {
			var oldestKey string
			var oldestTime time.Time
			for k, entry := range s.creditsCache {
				if oldestKey == "" || entry.fetchedAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = entry.fetchedAt
				}
			}
			if oldestKey != "" {
				delete(s.creditsCache, oldestKey)
			}
		}
	}
	s.creditsCache[member] = cachedOpenAIResetCreditDetails{
		details:    cloneOpenAIRateLimitResetCreditDetails(details),
		tokenHash:  tokenHash,
		resetGen:   capturedGen,
		observedAt: observedAt,
		fetchedAt:  now,
	}
}

func parseOpenAIResetCreditTimestamp(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("empty timestamp")
	}
	if ts, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return ts.UTC(), nil
	}
	ts, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return time.Time{}, err
	}
	return ts.UTC(), nil
}

func parseFreshCachedResetCredits(extra map[string]any, now time.Time) (*OpenAIRateLimitResetCredits, time.Time, bool) {
	if extra == nil {
		return nil, time.Time{}, false
	}
	raw, ok := extra[openaiQuotaResetCreditsKey]
	if !ok || raw == nil {
		return nil, time.Time{}, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, time.Time{}, false
	}
	var snap OpenAIResetCreditSnapshot
	if err := json.Unmarshal(encoded, &snap); err != nil {
		return nil, time.Time{}, false
	}
	if snap.Incomplete {
		return nil, time.Time{}, false
	}
	fetchedAt, err := parseOpenAIResetCreditTimestamp(snap.FetchedAt)
	if err != nil {
		return nil, time.Time{}, false
	}
	if now.Before(fetchedAt) || now.Sub(fetchedAt) >= openaiQuotaResetCreditReuseWindow {
		return nil, time.Time{}, false
	}
	if hasExpiredResetCredit(snap.Credits, now) {
		return nil, time.Time{}, false
	}
	return &OpenAIRateLimitResetCredits{
		AvailableCount: snap.AvailableCount,
		Credits:        append([]OpenAIRateLimitResetCreditDetail(nil), snap.Credits...),
	}, fetchedAt, true
}

// quotaLocalError preserves the cause for callers while distinguishing failures
// outside the quota HTTP exchange from transport failures at the selected exit.
type quotaLocalError struct{ error }

func (e quotaLocalError) Unwrap() error { return e.error }

func (s *OpenAIQuotaService) queryUsageWithOptions(
	ctx context.Context,
	accountID int64,
	includeResetCreditDetails bool,
	bypassCoalesce bool,
	reuseRecentResetCredits bool,
) (*OpenAIQuotaUsage, error) {
	accessToken, chatGPTAccountID, proxyURL, fedRAMP, err := s.prepareUpstreamCall(ctx, accountID)
	if err != nil {
		return nil, quotaLocalError{err}
	}
	identity, err := captureOpenAIQuotaIdentity(ctx, s.accountRepo, accountID, accessToken, chatGPTAccountID, proxyURL, fedRAMP)
	if err != nil {
		return nil, quotaLocalError{err}
	}
	egressAttempt, hasEgressAttempt := ctx.Value(quotaSnapshotEgressKey{}).(egressProbeAttempt)
	if hasEgressAttempt && accountEgressKey(identity) != egressAttempt.key {
		return nil, errQuotaEgressDeferred // The account's next sweep will use its current proxy.
	}

	member := quotaCacheIdentity(identity, chatGPTAccountID)
	tokenHash := hashOpenAIQuotaAccessToken(accessToken)

	for attempt := 0; attempt < 2; attempt++ {
		capturedGen := s.currentResetGen(member)

		payload, fetchErr := s.fetchQuotaWindows(ctx, accountID, identity, member, tokenHash, capturedGen, accessToken, chatGPTAccountID, proxyURL, fedRAMP, bypassCoalesce)
		if fetchErr != nil {
			return nil, fetchErr
		}
		if egressAttempt.probe {
			return payload, nil
		}
		// If a reset completed while the /wham/usage fetch was in flight, never
		// return the pre-reset sample to callers (which could overwrite post-reset
		// DB snapshots). Retry once under the new generation so callers receive
		// the post-reset state (hitting cache if already refreshed).
		if member != "" && s.currentResetGen(member) != capturedGen {
			if attempt == 0 {
				continue
			}
			return nil, errOpenAIQuotaSnapshotRejected
		}
		payload.queryIdentity = identity
		payload.cacheIdentity = member
		payload.resetGen = capturedGen
		payload.creditRedeemedAt, payload.creditWindowsReset, payload.creditResetWindows, err = s.latestQuotaRedemption(ctx, accountID, openAIResetIdentity(fedRAMP, chatGPTAccountID), payload.weeklyIdentity)
		if err != nil {
			return nil, quotaLocalError{fmt.Errorf("read confirmed quota redemption: %w", err)}
		}
		if !includeResetCreditDetails || !s.canUseResetCredits(ctx, accountID) {
			return payload, nil
		}
		if reuseRecentResetCredits {
			if cachedCredits, cachedObservedAt, fresh := parseFreshCachedResetCredits(identity.Extra, time.Now().UTC()); fresh {
				lastReset := s.lastResetTime(member)
				notSupersededByReset := lastReset.IsZero() || cachedObservedAt.After(lastReset)
				countMatches := payload.RateLimitResetCredits == nil ||
					payload.RateLimitResetCredits.AvailableCount == cachedCredits.AvailableCount
				if notSupersededByReset && countMatches {
					payload.RateLimitResetCredits = cachedCredits
					payload.resetCreditsObservedAt = cachedObservedAt
					payload.resetCreditsReused = true
					payload.resetCreditsIncomplete = false
					return payload, nil
				}
			}
		}

		var expectedCount *int
		if payload.RateLimitResetCredits != nil {
			c := payload.RateLimitResetCredits.AvailableCount
			expectedCount = &c
		}
		details, detailsObservedAt, detailsErr := s.fetchResetCreditDetails(ctx, accountID, identity, member, tokenHash, capturedGen, expectedCount, accessToken, chatGPTAccountID, proxyURL, fedRAMP, bypassCoalesce)
		if member != "" && s.currentResetGen(member) != capturedGen {
			if attempt == 0 {
				continue
			}
			return nil, errOpenAIQuotaSnapshotRejected
		}
		if detailsErr != nil {
			if ctx.Err() != nil {
				return nil, quotaLocalError{ctx.Err()}
			}
			kind := openAIHealthErrorKind(detailsErr)
			if kind == "auth_invalid" || kind == "auth_refresh_required" {
				return nil, detailsErr
			}
			payload.Warning = &OpenAIUpstreamHealth{Kind: kind, Source: "reset_credits", Message: detailsErr.Error()}
			payload.resetCreditsIncomplete = true
			if details == nil && payload.RateLimitResetCredits != nil {
				payload.resetCreditsObservedAt = payload.windowsObservedAt
			}
		}
		if details != nil {
			hasDetailCount := details.AvailableCount != nil
			if payload.RateLimitResetCredits == nil {
				payload.RateLimitResetCredits = &OpenAIRateLimitResetCredits{}
			}
			if details.CreditListPresent {
				payload.RateLimitResetCredits.Credits = details.Credits
			}
			switch {
			case hasDetailCount:
				payload.RateLimitResetCredits.AvailableCount = *details.AvailableCount
			case details.CreditListPresent:
				payload.RateLimitResetCredits.AvailableCount = details.AvailableCreditCount
			}
			payload.resetCreditsObservedAt = detailsObservedAt
			payload.resetCreditsReused = false
		}
		return payload, nil
	}
	return nil, errOpenAIQuotaSnapshotRejected
}

func (s *OpenAIQuotaService) fetchQuotaWindows(
	ctx context.Context,
	accountID int64,
	identity *Account,
	member, tokenHash string,
	capturedGen uint64,
	accessToken, chatGPTAccountID, proxyURL string,
	fedRAMP, bypassCoalesce bool,
) (*OpenAIQuotaUsage, error) {
	tokenHash = quotaReadCredentialKey(identity, tokenHash, proxyURL)
	if !bypassCoalesce && member != "" {
		if cached := s.loadCachedQuotaWindows(member, tokenHash, capturedGen, time.Now().UTC()); cached != nil {
			return cached, nil
		}
	}

	runFetch := func(callCtx context.Context) (*OpenAIQuotaUsage, error) {
		usage, fetchErr := s.executeQuotaWindowsFetch(callCtx, accountID, identity, accessToken, chatGPTAccountID, proxyURL, fedRAMP)
		if fetchErr != nil {
			return nil, fetchErr
		}
		if usage != nil && member != "" {
			s.storeCachedQuotaWindows(member, tokenHash, capturedGen, usage, time.Now().UTC())
		}
		return usage, nil
	}

	if bypassCoalesce || member == "" {
		return runFetch(ctx)
	}

	sfKey := fmt.Sprintf("%s|%s|%d", member, tokenHash, capturedGen)
	ch := s.windowsFetchGroup.DoChan(sfKey, func() (any, error) {
		sharedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openaiQuotaSharedFetchTimeout)
		defer cancel()
		return runFetch(sharedCtx)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		usage, _ := res.Val.(*OpenAIQuotaUsage)
		return cloneOpenAIQuotaUsage(usage), nil
	}
}

func (s *OpenAIQuotaService) fetchResetCreditDetails(
	ctx context.Context,
	accountID int64,
	identity *Account,
	member, tokenHash string,
	capturedGen uint64,
	expectedCount *int,
	accessToken, chatGPTAccountID, proxyURL string,
	fedRAMP, bypassCoalesce bool,
) (*openAIRateLimitResetCreditDetails, time.Time, error) {
	tokenHash = quotaReadCredentialKey(identity, tokenHash, proxyURL)
	if !bypassCoalesce && member != "" {
		if cached, observedAt, ok := s.loadCachedResetCreditDetails(member, tokenHash, capturedGen, expectedCount, time.Now().UTC()); ok {
			return cached, observedAt, nil
		}
	}

	runFetch := func(callCtx context.Context) resetCreditDetailsFetchResult {
		client, err := s.buildQuotaHTTPClient(identity.ID, proxyURL)
		if err != nil {
			return resetCreditDetailsFetchResult{
				err: infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "failed to build upstream client: %v", err),
			}
		}
		details, detailsErr := s.queryResetCreditDetails(callCtx, client, accessToken, chatGPTAccountID, fedRAMP, accountID, identity)
		observedAt := time.Now().UTC()
		if detailsErr == nil && details != nil && member != "" {
			s.storeCachedResetCreditDetails(member, tokenHash, capturedGen, details, observedAt, observedAt)
		}
		return resetCreditDetailsFetchResult{
			details:    details,
			observedAt: observedAt,
			err:        detailsErr,
		}
	}

	if bypassCoalesce || member == "" {
		res := runFetch(ctx)
		return res.details, res.observedAt, res.err
	}

	countSuffix := ""
	if expectedCount != nil {
		countSuffix = fmt.Sprintf("|%d", *expectedCount)
	}
	sfKey := fmt.Sprintf("%s|%s|%d%s", member, tokenHash, capturedGen, countSuffix)
	ch := s.creditsFetchGroup.DoChan(sfKey, func() (any, error) {
		sharedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openaiQuotaSharedFetchTimeout)
		defer cancel()
		return runFetch(sharedCtx), nil
	})
	select {
	case <-ctx.Done():
		return nil, time.Time{}, ctx.Err()
	case res := <-ch:
		fetchRes, _ := res.Val.(resetCreditDetailsFetchResult)
		return cloneOpenAIRateLimitResetCreditDetails(fetchRes.details), fetchRes.observedAt, fetchRes.err
	}
}

func (s *OpenAIQuotaService) executeQuotaWindowsFetch(
	ctx context.Context,
	accountID int64,
	identity *Account,
	accessToken, chatGPTAccountID, proxyURL string,
	fedRAMP bool,
) (*OpenAIQuotaUsage, error) {
	client, err := s.buildQuotaHTTPClient(identity.ID, proxyURL)
	if err != nil {
		return nil, quotaLocalError{infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "failed to build upstream client: %v", err)}
	}

	agentIdentity := identity.IsOpenAIAgentIdentity()
	egressAttempt, _ := ctx.Value(quotaSnapshotEgressKey{}).(egressProbeAttempt)

	var wirePayload openAIQuotaUsageWire
	for recovered := false; ; {
		wirePayload = openAIQuotaUsageWire{}
		quotaHeaders, expectedTaskID, headerErr := s.buildCodexQuotaIdentityHeaders(ctx, identity, accessToken, chatGPTAccountID, fedRAMP)
		if headerErr != nil {
			return nil, quotaLocalError{infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", headerErr)}
		}
		queryStarted := time.Now().UTC()
		resp, err := s.getQuotaResponse(ctx, client, quotaHeaders, chatGPTUsageURL, identity, "quota")
		if err != nil {
			return nil, err
		}
		if !resp.IsSuccessState() {
			if agentIdentity && !egressAttempt.probe && !recovered && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, []byte(resp.String())) {
				recovered = true
				if err := ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, identity, expectedTaskID); err != nil {
					return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "agent identity task recovery failed: %v", err)
				}
				continue
			}
			status := resp.StatusCode
			body := truncate(s.redactQuotaErrorBody(ctx, accountID, resp.String()), 240)
			slog.Warn("openai_quota_query_failed", "account_id", accountID, "status", status, "body", body)
			diagnostic := observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, "quota", status, resp.Bytes())
			return nil, &httpclient.HTTPStatusError{StatusCode: status, Err: diagnostic}
		}
		if err := json.Unmarshal(resp.Bytes(), &wirePayload); err != nil {
			return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_UPSTREAM_INVALID_RESPONSE", "upstream returned invalid quota JSON").WithCause(err)
		}
		wirePayload.Usage.windowsObservedAt = time.Now().UTC()
		wirePayload.Usage.windowsQueryStartedAt = queryStarted
		break
	}
	payload := wirePayload.Usage
	payload.queryIdentity = identity
	payload.workspaceMatched = quotaIdentityMatches(chatGPTAccountID, payload.AccountID)
	payload.memberMatched = quotaIdentityMatches(identity.GetChatGPTUserID(), payload.UserID)
	payload.weeklyIdentity = weeklyQuotaIdentity(identity, chatGPTAccountID)
	if (payload.workspaceMatched != nil && !*payload.workspaceMatched) || (payload.memberMatched != nil && !*payload.memberMatched) {
		return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_IDENTITY_MISMATCH", "Upstream quota response does not match the query identity")
	}
	if !payload.RateLimitPresent {
		return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_UPSTREAM_INVALID_RESPONSE", "upstream response omitted required rate_limit field")
	}
	_ = observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, "quota", http.StatusOK, nil)

	payload.FetchedAt = payload.windowsObservedAt.Unix()
	return &payload, nil
}

// Each read gets its own attempt budget. Only the final transport failure is
// persisted; caller cancellation says nothing about upstream account health.
// Credit consumption must not use this read-only retry path.
func (s *OpenAIQuotaService) getQuotaResponse(ctx context.Context, client *req.Client, headers map[string]string, endpoint string, identity *Account, source string) (*req.Response, error) {
	resp, err := readReqResponse(ctx, openaiQuotaUpstreamTimeout, func(callCtx context.Context) (*req.Response, error) {
		return client.R().SetContext(callCtx).SetRetryCount(0).SetHeaders(headers).Get(endpoint)
	})
	if ctx.Err() != nil {
		return nil, quotaLocalError{ctx.Err()}
	}
	if err != nil {
		if resp != nil && resp.Response != nil && resp.StatusCode >= http.StatusMultipleChoices {
			status := resp.StatusCode
			diagnostic := observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, source, status, resp.Bytes())
			return nil, &httpclient.HTTPStatusError{StatusCode: status, Err: diagnostic}
		}
		message := err.Error()
		kind, network := classifyEgressNetworkError(err)
		if network {
			message = egressErrorSample(err)
		}
		body, _ := json.Marshal(map[string]any{"error": map[string]string{"message": message}})
		diagnostic := observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, source, 0, body)
		if network {
			diagnostic = infraerrors.FromError(diagnostic).WithCause(quotaTransportKind(kind))
		}
		return nil, diagnostic
	}
	return resp, nil
}

// CacheResetCreditsSnapshot persists a complete reset-credit snapshot after an
// explicit UI refresh. The snapshot is written to the account that was queried
// (for a spark shadow that is the shadow row, even though the credits belong to
// its parent) because it is a per-row display cache: each row caches exactly
// what its own card renders, and shadows cannot consume credits anyway.
func (s *OpenAIQuotaService) CacheResetCreditsSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	if usage == nil {
		return infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_EMPTY_USAGE", "openai quota query returned an empty result")
	}
	if !s.IsResetGenerationCurrent(usage) {
		return errOpenAIQuotaSnapshotRejected
	}
	observedAt := usage.resetCreditsObservedAt
	if observedAt.IsZero() && usage.resetCreditsIncomplete && !usage.windowsObservedAt.IsZero() {
		observedAt = usage.windowsObservedAt
	}
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	return s.cacheResetCreditsSnapshotAt(ctx, accountID, usage.queryIdentity, usage.RateLimitResetCredits, observedAt, usage.resetCreditsIncomplete)
}

// CacheCreditsSnapshot stores the queried row's display snapshot independently
// of reset-credit expiration details. A successful read with absent credits
// replaces the previous balance with unknown, never with a fabricated zero.
func (s *OpenAIQuotaService) CacheCreditsSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, scopedAccountOperation(ctx, "openai.quota.read"), true); err != nil {
		return err
	}
	if usage == nil {
		return infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_EMPTY_USAGE", "openai quota query returned an empty result")
	}
	if err := s.accountRepo.UpdateExtra(ctx, accountID, map[string]any{
		openaiQuotaCreditsKey: openAICreditsSnapshot{Credits: usage.Credits, FetchedAt: usage.FetchedAt},
	}); err != nil {
		return infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_CACHE_WRITE_FAILED", "failed to cache Codex credits").WithCause(err)
	}
	return nil
}

// CacheWhamWindowsSnapshot persists observed 5h/7d WHAM windows (including
// spark shadows) under the monotonic WHAM generation and identity guard.
func (s *OpenAIQuotaService) CacheWhamWindowsSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, scopedAccountOperation(ctx, "openai.quota.read"), true); err != nil {
		return err
	}
	if usage == nil {
		return infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_EMPTY_USAGE", "openai quota query returned an empty result")
	}
	if !s.IsResetGenerationCurrent(usage) {
		return errOpenAIQuotaSnapshotRejected
	}
	if !usage.RateLimitPresent || usage.windowsObservedAt.IsZero() {
		return nil
	}
	writer, ok := s.accountRepo.(OpenAICodexWhamSnapshotRepository)
	if !ok {
		return fmt.Errorf("account repository does not support monotonic WHAM snapshots")
	}
	isShadow := usage.queryIdentity != nil && usage.queryIdentity.ID > 0 && usage.queryIdentity.ID != accountID
	updates := buildCodexWhamWindowExtraUpdates(usage, usage.windowsObservedAt, isShadow)
	applied, err := writer.UpdateOpenAICodexWhamSnapshotIfNewer(ctx, accountID, usage.queryIdentity, codexWhamSnapshotGeneration(updates), updates)
	if err != nil {
		return err
	}
	if !applied {
		return errOpenAIQuotaSnapshotRejected
	}
	return nil
}

// CachePostResetSnapshot persists the observed windows and credit balance with
// their own generation guards, including when only one window actually reset.
func (s *OpenAIQuotaService) CachePostResetSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	ctx = WithScopedAdminAccountOperation(ctx, "openai.quota.reset")
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, "openai.quota.reset", true); err != nil {
		return err
	}
	if usage != nil {
		if err := s.CacheWhamWindowsSnapshot(ctx, accountID, usage); err != nil {
			return err
		}
	}
	return s.CacheResetCreditsSnapshot(ctx, accountID, usage)
}

var errOpenAIQuotaSnapshotRejected = infraerrors.Conflict("OPENAI_QUOTA_SNAPSHOT_REJECTED", "Account identity or quota snapshot changed; refresh quota again")

func (s *OpenAIQuotaService) cacheResetCreditsSnapshotAt(ctx context.Context, accountID int64, identity *Account, credits *OpenAIRateLimitResetCredits, observedAt time.Time, incomplete bool) error {
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, scopedAccountOperation(ctx, "openai.quota.read"), true); err != nil {
		return err
	}
	if credits == nil {
		return infraerrors.New(
			http.StatusBadGateway,
			"OPENAI_QUOTA_RESET_CREDITS_REFRESH_FAILED",
			"failed to refresh reset-credit details; cached data was preserved",
		)
	}
	writer, ok := s.accountRepo.(OpenAIResetCreditSnapshotRepository)
	if !ok {
		return infraerrors.New(
			http.StatusInternalServerError,
			"OPENAI_QUOTA_CACHE_WRITE_FAILED",
			"account repository does not support monotonic reset-credit snapshots",
		)
	}
	fetchedAt := formatCodexWhamSnapshotGeneration(observedAt)
	snapshot := &OpenAIResetCreditSnapshot{
		AvailableCount: credits.AvailableCount,
		Credits:        append([]OpenAIRateLimitResetCreditDetail(nil), credits.Credits...),
		FetchedAt:      fetchedAt,
		Incomplete:     incomplete,
	}
	applied, err := writer.UpdateOpenAIResetCreditSnapshotIfNewer(ctx, accountID, identity, fetchedAt, snapshot)
	if err != nil {
		return infraerrors.New(
			http.StatusInternalServerError,
			"OPENAI_QUOTA_CACHE_WRITE_FAILED",
			"failed to cache reset-credit details",
		).WithCause(err)
	}
	if !applied {
		return errOpenAIQuotaSnapshotRejected
	}
	return nil
}

func (s *OpenAIQuotaService) queryResetCreditDetails(ctx context.Context, client *req.Client, accessToken, chatGPTAccountID string, fedRAMP bool, accountID int64, identity *Account) (*openAIRateLimitResetCreditDetails, error) {
	quotaHeaders, _, headerErr := s.buildCodexQuotaHeaders(ctx, accountID, accessToken, chatGPTAccountID, fedRAMP)
	if headerErr != nil {
		slog.Warn("openai_quota_reset_credit_details_auth_failed", "account_id", accountID, "error", headerErr)
		return nil, headerErr
	}
	return s.readResetCreditDetails(ctx, client, quotaHeaders, accountID, identity)
}

func (s *OpenAIQuotaService) readResetCreditDetails(ctx context.Context, client *req.Client, quotaHeaders map[string]string, accountID int64, identity *Account) (*openAIRateLimitResetCreditDetails, error) {
	resp, err := s.getQuotaResponse(ctx, client, quotaHeaders, chatGPTRateLimitCreditsURL, identity, "reset_credits")
	if err != nil {
		return nil, err
	}
	if !resp.IsSuccessState() {
		slog.Warn("openai_quota_reset_credit_details_failed", "account_id", accountID, "status", resp.StatusCode)
		return nil, observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, "reset_credits", resp.StatusCode, resp.Bytes())
	}
	details, err := parseOpenAIRateLimitResetCreditDetails(resp.Bytes())
	if err != nil {
		slog.Warn("openai_quota_reset_credit_details_parse_failed", "account_id", accountID, "error", err)
		failure := observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, "reset_credits", http.StatusBadGateway,
			[]byte(`{"error":{"message":"Invalid reset-credit response"}}`))
		if details.AvailableCount != nil {
			return &details, failure
		}
		return nil, failure
	}
	if details.AvailableCount == nil && !details.CreditListPresent {
		return nil, observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, "reset_credits", http.StatusBadGateway,
			[]byte(`{"error":{"message":"Reset-credit response omitted count and credits"}}`))
	}
	_ = observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, "reset_credits", http.StatusOK, nil)
	return &details, nil
}

func (s *OpenAIQuotaService) resetCredit(ctx context.Context, accountID int64, redeemRequestID string, selection openAIManualResetSelection) (*OpenAIQuotaResetResult, error) {
	ctx = WithScopedAdminAccountOperation(ctx, "openai.quota.reset")
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, "openai.quota.reset", false); err != nil {
		return nil, err
	}
	// Shadow guard: resetting credits via a shadow account would silently
	// operate on the parent's quota; that is surprising and unwanted. Callers
	// must reset the parent account directly.
	//
	// Fail-closed: if the account cannot be loaded (transient DB error), we
	// must NOT fall through to prepareUpstreamCall. That function resolves a
	// shadow to its parent and would perform a parent-level reset — exactly
	// what this guard must prevent. Return the load error instead.
	if s.accountRepo != nil {
		acc, loadErr := s.accountRepo.GetByID(ctx, accountID)
		if loadErr != nil {
			return nil, infraerrors.Newf(http.StatusNotFound, "OPENAI_QUOTA_ACCOUNT_NOT_FOUND", "account not found: %v", loadErr)
		}
		if acc.IsShadow() {
			return nil, ErrSparkShadowResetNotSupported
		}
		if acc.IsOpenAIPersonalAccessToken() && !s.isCodexPATResetCreditsEnabled(ctx) {
			return nil, ErrOpenAIPATResetCreditsDisabled
		}
	}

	accessToken, chatGPTAccountID, proxyURL, fedRAMP, err := s.prepareUpstreamCall(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if selection.accountIdentity != "" && openAIResetIdentity(fedRAMP, chatGPTAccountID) != selection.accountIdentity {
		return nil, infraerrors.Conflict("OPENAI_CREDENTIALS_CHANGED", "Account identity changed during reset")
	}
	identity, err := captureOpenAIQuotaIdentity(ctx, s.accountRepo, accountID, accessToken, chatGPTAccountID, proxyURL, fedRAMP)
	if err != nil {
		return nil, err
	}
	if selection.memberIdentity != "" && weeklyQuotaIdentity(identity, chatGPTAccountID) != selection.memberIdentity {
		return nil, infraerrors.Conflict("OPENAI_CREDENTIALS_CHANGED", "Account member identity changed during reset")
	}

	client, err := s.buildQuotaHTTPClient(identity.ID, proxyURL)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "failed to build upstream client: %v", err)
	}

	if selection.persist != nil {
		lookupCtx, cancelLookup := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
		headers, _, headerErr := s.buildCodexQuotaIdentityHeaders(lookupCtx, identity, accessToken, chatGPTAccountID, fedRAMP)
		if headerErr != nil {
			cancelLookup()
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", headerErr)
		}
		details, detailsErr := s.readResetCreditDetails(lookupCtx, client, headers, accountID, identity)
		cancelLookup()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if detailsErr == nil {
			selection.creditID = earliestOpenAIResetCreditID(details)
		}
		if err := selection.persist(selection.creditID); err != nil {
			return nil, err
		}
	}
	consumeBody := map[string]string{"redeem_request_id": redeemRequestID}
	if selection.creditID != "" {
		consumeBody["credit_id"] = selection.creditID
	}

	callCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	agentIdentity := identity.IsOpenAIAgentIdentity()

	var payload OpenAIQuotaResetResult
	for recovered := false; ; {
		headers, expectedTaskID, headerErr := s.buildCodexQuotaIdentityHeaders(callCtx, identity, accessToken, chatGPTAccountID, fedRAMP)
		if headerErr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", headerErr)
		}
		headers["content-type"] = "application/json"
		resp, err := client.R().
			SetContext(callCtx).
			SetHeaders(headers).
			SetBody(consumeBody).
			Post(chatGPTRateLimitResetURL)
		if err != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_RESET_REQUEST_FAILED", "upstream request failed: %v", err)
		}
		if !resp.IsSuccessState() {
			if agentIdentity && !recovered && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, []byte(resp.String())) {
				recovered = true
				if err := s.recoverAgentIdentityTask(ctx, accountID, expectedTaskID); err != nil {
					return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "agent identity task recovery failed: %v", err)
				}
				identity, err = captureOpenAIQuotaIdentity(ctx, s.accountRepo, accountID, accessToken, chatGPTAccountID, proxyURL, fedRAMP)
				if err != nil {
					return nil, err
				}
				if selection.memberIdentity != "" && weeklyQuotaIdentity(identity, chatGPTAccountID) != selection.memberIdentity {
					return nil, infraerrors.Conflict("OPENAI_CREDENTIALS_CHANGED", "Account member identity changed during reset")
				}
				continue
			}
			status := resp.StatusCode
			body := truncate(s.redactQuotaErrorBody(callCtx, accountID, resp.String()), 240)
			slog.Warn("openai_quota_reset_failed", "account_id", accountID, "status", status, "body", body)
			return nil, observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, "quota_reset", status, resp.Bytes())
		}
		var decoded struct {
			Code         string                  `json:"code"`
			Credit       *OpenAIQuotaResetCredit `json:"credit"`
			WindowsReset *int                    `json:"windows_reset"`
		}
		if err := json.Unmarshal(resp.Bytes(), &decoded); err != nil || decoded.WindowsReset == nil || *decoded.WindowsReset < 0 {
			return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_RESET_RESPONSE_INVALID", "Reset response is missing a valid window count")
		}
		switch decoded.Code {
		case "reset", "nothing_to_reset", "no_credit", "already_redeemed":
			payload = OpenAIQuotaResetResult{Code: decoded.Code, Credit: decoded.Credit, WindowsReset: *decoded.WindowsReset}
		default:
			return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_RESET_RESPONSE_INVALID", "Reset response contains an unrecognized outcome")
		}
		break
	}

	slog.Info("openai_quota_reset_success",
		"account_id", accountID,
		"code", payload.Code,
		"windows_reset", payload.WindowsReset,
	)
	_ = observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, "quota_reset", http.StatusOK, nil)
	payload.memberIdentity = weeklyQuotaIdentity(identity, chatGPTAccountID)
	payload.requestIdentity = identity
	payload.resetWindows = inferResetWindowsFromPreResetSnapshot(identity, payload.WindowsReset)
	s.bumpResetGenAndInvalidate(quotaCacheIdentity(identity, chatGPTAccountID))
	return &payload, nil
}

// canUseResetCredits reports whether the account (resolving spark shadows to
// their credential parent) may issue reset-credit requests. Non-PAT accounts
// are always allowed; PAT accounts follow the global switch and fail closed
// when the account, its parent, or the switch cannot be read.
func (s *OpenAIQuotaService) canUseResetCredits(ctx context.Context, accountID int64) bool {
	if s == nil || s.accountRepo == nil {
		return false
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return false
	}
	if account.IsShadow() {
		account, err = resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil || account == nil {
			return false
		}
	}
	return !account.IsOpenAIPersonalAccessToken() || s.isCodexPATResetCreditsEnabled(ctx)
}

func (s *OpenAIQuotaService) isCodexPATResetCreditsEnabled(ctx context.Context) bool {
	return s != nil && s.codexPATResetCreditsEnabled != nil && s.codexPATResetCreditsEnabled(ctx)
}

// prepareUpstreamCall loads the account, validates it, obtains a fresh access
// token via the shared TokenProvider, and resolves the chatgpt-account-id and
// proxy URL. Centralized so QueryUsage / ResetCredit share validation.
func (s *OpenAIQuotaService) prepareUpstreamCall(ctx context.Context, accountID int64) (accessToken, chatGPTAccountID, proxyURL string, fedRAMP bool, err error) {
	if s == nil || s.accountRepo == nil || (s.quotaClientFactory == nil && s.privacyClientFactory == nil) {
		return "", "", "", false, infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_NOT_CONFIGURED", "openai quota service is not configured")
	}

	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return "", "", "", false, infraerrors.Newf(http.StatusNotFound, "OPENAI_QUOTA_ACCOUNT_NOT_FOUND", "account not found: %v", err)
	}
	if account == nil {
		return "", "", "", false, infraerrors.New(http.StatusNotFound, "OPENAI_QUOTA_ACCOUNT_NOT_FOUND", "account not found")
	}
	if err := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), true); err != nil {
		return "", "", "", false, err
	}
	if account.Platform != PlatformOpenAI {
		return "", "", "", false, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_INVALID_PLATFORM", "account is not an OpenAI account")
	}
	if account.Type != AccountTypeOAuth {
		return "", "", "", false, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_INVALID_TYPE", "account is not an OAuth account")
	}

	// Spark shadow accounts do not hold their own credentials; resolve to the
	// parent account so that chatgpt_account_id / access_token / proxy all come
	// from the parent. This must happen BEFORE the chatgpt_account_id check.
	if account.IsShadow() {
		resolved, rerr := resolveCredentialAccount(ctx, s.accountRepo, account)
		if rerr != nil {
			return "", "", "", false, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_SHADOW_RESOLVE_FAILED", "failed to resolve shadow account: %v", rerr)
		}
		account = resolved
		if err := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), false); err != nil {
			return "", "", "", false, err
		}
	}

	chatGPTAccountID = strings.TrimSpace(account.GetCredential("chatgpt_account_id"))
	if chatGPTAccountID == "" {
		// Fall back to organization_id — some legacy accounts only persisted poid.
		chatGPTAccountID = strings.TrimSpace(account.GetCredential("organization_id"))
	}
	if chatGPTAccountID == "" {
		return "", "", "", false, infraerrors.New(http.StatusBadRequest, "OPENAI_QUOTA_MISSING_ACCOUNT_ID", "chatgpt_account_id is missing; please re-authorize this account")
	}

	if !account.IsOpenAIAgentIdentity() {
		if s.tokenProvider == nil {
			return "", "", "", false, infraerrors.New(http.StatusInternalServerError, "OPENAI_QUOTA_NOT_CONFIGURED", "openai quota token provider is not configured")
		}
		accessToken, err = s.tokenProvider.GetAccessToken(ctx, account)
		if err != nil {
			if isNonRetryableRefreshError(err) && !isSharedProviderRefreshError(err) {
				body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": "token_invalidated", "message": err.Error()}})
				return "", "", "", false, observeOpenAIUpstreamResponse(ctx, s.accountRepo, account, "token_refresh", http.StatusUnauthorized, body)
			}
			return "", "", "", false, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_TOKEN_UNAVAILABLE", "failed to acquire access token: %v", err)
		}
		if strings.TrimSpace(accessToken) == "" {
			return "", "", "", false, infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_TOKEN_UNAVAILABLE", "access token is empty")
		}
	}
	fedRAMP = account.IsChatGPTAccountFedRAMP()

	proxyURL, err = resolveStrictAccountProxyURL(ctx, s.proxyRepo, account)
	if err != nil {
		return "", "", "", false, err
	}

	return accessToken, chatGPTAccountID, proxyURL, fedRAMP, nil
}

func (s *OpenAIQuotaService) recoverAgentIdentityTask(ctx context.Context, accountID int64, expectedTaskID string) error {
	if s == nil || s.accountRepo == nil {
		return fmt.Errorf("account repository is unavailable")
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return fmt.Errorf("account is unavailable")
	}
	if scopeErr := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), true); scopeErr != nil {
		return scopeErr
	}
	if account.IsShadow() {
		account, err = resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil || account == nil {
			return fmt.Errorf("credential account is unavailable")
		}
	}
	if scopeErr := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), false); scopeErr != nil {
		return scopeErr
	}
	if !account.IsOpenAIAgentIdentity() {
		return nil
	}
	return ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, account, expectedTaskID)
}

func (s *OpenAIQuotaService) buildCodexQuotaHeaders(ctx context.Context, accountID int64, accessToken, chatGPTAccountID string, fedRAMP bool) (map[string]string, string, error) {
	headers := buildCodexCommonHeaders(accessToken, chatGPTAccountID, fedRAMP, "")
	if s == nil || s.accountRepo == nil {
		if adminaccess.RestrictedFromContext(ctx) != nil {
			return nil, "", infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在")
		}
		return headers, "", nil
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if scopeErr := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), true); scopeErr != nil {
		return nil, "", scopeErr
	}
	if err != nil || account == nil {
		if adminaccess.RestrictedFromContext(ctx) != nil {
			return nil, "", infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在")
		}
		if strings.TrimSpace(accessToken) == "" {
			return nil, "", fmt.Errorf("agent identity account credentials are unavailable")
		}
		return headers, "", nil
	}
	if account.IsShadow() {
		if resolved, resolveErr := resolveCredentialAccount(ctx, s.accountRepo, account); resolveErr == nil && resolved != nil {
			account = resolved
			if scopeErr := scopedAccountAccess(ctx, s.accountRepo, account, scopedAccountOperation(ctx, "openai.quota.read"), false); scopeErr != nil {
				return nil, "", scopeErr
			}
		} else if adminaccess.RestrictedFromContext(ctx) != nil {
			return nil, "", infraerrors.NotFound("SCOPED_ACCOUNT_NOT_FOUND", "账户不存在")
		} else if strings.TrimSpace(accessToken) == "" {
			return nil, "", fmt.Errorf("agent identity shadow credentials are unavailable")
		}
	}
	return s.buildCodexQuotaIdentityHeaders(ctx, account, accessToken, chatGPTAccountID, fedRAMP)
}

// Sign with the same credential snapshot carried by the quota response.
func (s *OpenAIQuotaService) buildCodexQuotaIdentityHeaders(ctx context.Context, account *Account, accessToken, chatGPTAccountID string, fedRAMP bool) (map[string]string, string, error) {
	overrideUA := ""
	if account != nil {
		overrideUA = account.GetOpenAIUserAgent()
	}
	headers := buildCodexCommonHeaders(accessToken, chatGPTAccountID, fedRAMP, overrideUA)
	if !account.IsOpenAIAgentIdentity() {
		return headers, "", nil
	}
	if err := ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, account, ""); err != nil {
		return nil, "", err
	}
	if firstStringValue(account.Credentials, "chatgpt_account_id", "organization_id") != chatGPTAccountID || account.IsChatGPTAccountFedRAMP() != fedRAMP {
		return nil, "", infraerrors.Conflict("OPENAI_CREDENTIALS_CHANGED", "Account connection changed; retry the query")
	}
	key, err := agentIdentityKeyFromAccount(account)
	if err != nil {
		return nil, "", err
	}
	assertion, err := buildAgentAssertion(key, time.Now())
	if err != nil {
		return nil, "", err
	}
	headers["authorization"] = assertion
	return headers, key.taskID, nil
}

func (s *OpenAIQuotaService) redactQuotaErrorBody(ctx context.Context, accountID int64, body string) string {
	if s == nil || s.accountRepo == nil {
		return body
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil || account == nil {
		return body
	}
	return string(redactAgentIdentitySensitiveBodyForAccount(ctx, s.accountRepo, account, []byte(body)))
}

// buildCodexCommonHeaders sets canonical Codex CLI headers for /wham/* quota
// endpoints, keeping identity consistent with main /codex/responses traffic
// (no browser UA, sec-fetch-*, Codex Desktop, or zh-CN mixing).
func buildCodexCommonHeaders(accessToken, chatGPTAccountID string, fedRAMP bool, overrideUA string) map[string]string {
	identity := resolveCodexOutboundIdentity(overrideUA)
	headers := map[string]string{
		"authorization":      "Bearer " + accessToken,
		"chatgpt-account-id": chatGPTAccountID,
		"user-agent":         identity.userAgent,
		"originator":         identity.originator,
		"accept":             "application/json",
	}
	if fedRAMP {
		headers["x-openai-fedramp"] = "true"
	}
	return headers
}

// buildCodexSparkWindowExtraUpdates extracts Codex Spark usage windows from the
// /wham/usage response body's additional_rate_limits, matching the entry with
// MeteredFeature == "codex_bengalfox". It produces plain codex_* keys (NOT the
// Method-Z "codex_spark_" prefix) so that a spark shadow account's extra map
// is populated with the same key names used by the scheduling / frontend layers.
// Returns nil when no codex_bengalfox entry is present or when the RateLimit
// yields no window data.
func buildCodexSparkWindowExtraUpdates(usage *OpenAIQuotaUsage, now time.Time) map[string]any {
	if usage == nil {
		return nil
	}
	var spark *OpenAIRateLimit
	for i := range usage.AdditionalRateLimits {
		a := usage.AdditionalRateLimits[i]
		if a.MeteredFeature == "codex_bengalfox" {
			spark = a.RateLimit
			break
		}
	}
	if spark == nil {
		// A successful /wham/usage response without codex_bengalfox is
		// authoritative absence for a Spark shadow.
		return buildCodexWhamRateLimitExtraUpdates(nil, now)
	}
	return buildCodexWhamRateLimitExtraUpdates(spark, now)
}

// buildCodexWhamWindowExtraUpdates maps a successful /wham/usage response to
// canonical 5h/7d fields and explicit presence markers. A successful response
// with a null window is authoritative absence; request failures never call this
// helper and therefore preserve the previous state.
func buildCodexWhamWindowExtraUpdates(usage *OpenAIQuotaUsage, now time.Time, spark bool) map[string]any {
	if usage == nil {
		return nil
	}
	updates := buildCodexWhamRateLimitExtraUpdates(usage.RateLimit, now)
	if spark {
		updates = buildCodexSparkWindowExtraUpdates(usage, now)
	} else {
		updates["codex_wham_credit_redeemed_at"] = usage.creditRedeemedAt
		updates["codex_wham_credit_windows_reset"] = usage.creditWindowsReset
		if usage.creditResetWindows != "" {
			updates[OpenAICreditResetWindowsKey] = usage.creditResetWindows
		}
		updates["codex_wham_plan_type"] = strings.TrimSpace(usage.PlanType)
	}
	updates[weeklyQuotaIdentityKey] = usage.weeklyIdentity
	updates["codex_wham_pool"] = "main"
	if spark {
		updates["codex_wham_pool"] = "spark"
	}
	updates["codex_wham_plan_type"] = strings.TrimSpace(usage.PlanType)
	if !usage.windowsQueryStartedAt.IsZero() {
		updates["codex_wham_query_started_at"] = usage.windowsQueryStartedAt.UTC().Format(time.RFC3339Nano)
	}
	updates["codex_wham_workspace_matched"] = usage.workspaceMatched
	updates["codex_wham_member_matched"] = usage.memberMatched
	return updates
}

func buildCodexWhamRateLimitExtraUpdates(rateLimit *OpenAIRateLimit, now time.Time) map[string]any {
	updates := map[string]any{
		codexWham5hWindowPresentKey: false,
		codexWham7dWindowPresentKey: false,
		// This timestamp is also the quota-generation CAS token. Preserve
		// sub-second precision so concurrent refreshes in the same second do
		// not collapse into one indistinguishable generation.
		codexWhamUsageUpdatedAtKey: formatCodexWhamSnapshotGeneration(now),
		codexWhamPresenceSchemaKey: codexWhamPresenceSchemaV1,
		"codex_usage_updated_at":   now.UTC().Format(time.RFC3339),
	}
	if rateLimit == nil {
		clearAbsentCodexWindowExtra(updates, "5h")
		clearAbsentCodexWindowExtra(updates, "7d")
		return updates
	}

	// Reuse OpenAICodexUsageSnapshot / Normalize to map primary/secondary windows
	// to canonical 5h/7d buckets (same logic as probeOpenAICodexSnapshot).
	snap := &OpenAICodexUsageSnapshot{}
	if w := rateLimit.PrimaryWindow; w != nil {
		if !w.usedPercentMissing {
			snap.PrimaryUsedPercent = &w.UsedPercent
		}
		ra := int(w.ResetAfterSeconds)
		snap.PrimaryResetAfterSeconds = &ra
		wm := int(w.LimitWindowSeconds / 60)
		snap.PrimaryWindowMinutes = &wm
	}
	if w := rateLimit.SecondaryWindow; w != nil {
		if !w.usedPercentMissing {
			snap.SecondaryUsedPercent = &w.UsedPercent
		}
		ra := int(w.ResetAfterSeconds)
		snap.SecondaryResetAfterSeconds = &ra
		wm := int(w.LimitWindowSeconds / 60)
		snap.SecondaryWindowMinutes = &wm
	}

	normalized := snap.Normalize()
	if normalized == nil {
		clearAbsentCodexWindowExtra(updates, "5h")
		clearAbsentCodexWindowExtra(updates, "7d")
		return updates
	}

	for _, window := range []struct {
		kind       string
		minutes    *int
		resetAfter *int
		used       *float64
	}{
		{"5h", normalized.Window5hMinutes, normalized.Reset5hSeconds, normalized.Used5hPercent},
		{"7d", normalized.Window7dMinutes, normalized.Reset7dSeconds, normalized.Used7dPercent},
	} {
		if window.minutes == nil {
			clearAbsentCodexWindowExtra(updates, window.kind)
			continue
		}
		reading := rateLimit.SecondaryWindow
		if window.minutes == snap.PrimaryWindowMinutes {
			reading = rateLimit.PrimaryWindow
		}
		prefix, wham := "codex_"+window.kind+"_", "codex_wham_"+window.kind+"_"
		updates[wham+"window_present"] = true
		// An explicit null clears the previous number when the snapshot is merged into extra.
		var used any
		if window.used != nil {
			used = *window.used
		}
		updates[prefix+"used_percent"], updates[wham+"used_percent"] = used, used
		updates[prefix+"reset_after_seconds"] = *window.resetAfter
		updates[prefix+"window_minutes"] = *window.minutes
		updates[wham+"window_seconds"] = reading.LimitWindowSeconds
		updates[wham+"reported_reset_at"] = reading.ResetAt
		updates[wham+"reset_after_seconds"] = reading.ResetAfterSeconds
		reset := codexResetAtRFC3339(now, window.resetAfter)
		if reading.ResetAt > 0 {
			absolute := time.Unix(reading.ResetAt, 0).UTC().Format(time.RFC3339)
			reset = &absolute
		}
		if reset != nil {
			updates[prefix+"reset_at"], updates[wham+"reset_at"] = *reset, *reset
		}
	}
	return updates
}

func clearAbsentCodexWindowExtra(updates map[string]any, window string) {
	prefix := "codex_" + window + "_"
	for _, suffix := range []string{"used_percent", "reset_after_seconds", "window_minutes", "reset_at"} {
		updates[prefix+suffix] = nil
	}
	// WHAM 专写副本同步清除，保持"权威缺席"语义对恢复判定同样成立。
	updates["codex_wham_"+window+"_used_percent"] = nil
	updates["codex_wham_"+window+"_reset_at"] = nil
	updates["codex_wham_"+window+"_window_seconds"] = nil
	updates["codex_wham_"+window+"_reported_reset_at"] = nil
	updates["codex_wham_"+window+"_reset_after_seconds"] = nil
	// 同步清除历史遗留 primary/secondary 原始键，防止降档去窗后调度回退读取脏键。
	for _, legacy := range []string{"codex_primary_", "codex_secondary_"} {
		for _, suffix := range []string{"used_percent", "reset_after_seconds", "window_minutes", "reset_at"} {
			updates[legacy+suffix] = nil
		}
	}
}

// mapUpstreamStatus collapses upstream HTTP statuses into a stable set we
// surface from the admin handler. 4xx upstream errors are surfaced as 502
// (BadGateway) so callers can distinguish "your input is bad" (400) from
// "upstream said no" (502). Upstream authentication must not invalidate the admin session.
func mapUpstreamStatus(status int) int {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return http.StatusBadGateway
	case status == http.StatusTooManyRequests:
		return http.StatusTooManyRequests
	case status >= 400 && status < 500:
		return http.StatusBadGateway
	case status >= 500:
		return http.StatusBadGateway
	default:
		return http.StatusBadGateway
	}
}
