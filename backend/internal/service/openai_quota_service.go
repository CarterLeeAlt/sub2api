package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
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
	chatGPTUsageURL             = "https://chatgpt.com/backend-api/wham/usage"
	chatGPTRateLimitCreditsURL  = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits"
	chatGPTRateLimitResetURL    = "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume"
	openaiQuotaUpstreamTimeout  = 20 * time.Second
	openaiQuotaCodexBeta        = "codex-1"
	openaiQuotaCodexOriginator  = "Codex Desktop"
	openaiQuotaCodexLanguageTag = "zh-CN"
	openaiQuotaSecFetchSite     = "none"
	openaiQuotaSecFetchMode     = "no-cors"
	openaiQuotaSecFetchDest     = "empty"
	openaiQuotaResetCreditsKey  = "codex_reset_credit_snapshot"
	openaiQuotaCreditsKey       = "codex_credits_snapshot"
)

// OpenAIRateLimitWindow describes a single rate-limit window returned by
// /wham/usage. The upstream returns an explicit `null` window when the slot
// is unused, so consumers should treat a nil pointer as "no data".
type OpenAIRateLimitWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"`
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
type OpenAIResetCreditSnapshot struct {
	AvailableCount int                                `json:"available_count"`
	Credits        []OpenAIRateLimitResetCreditDetail `json:"credits,omitempty"`
	FetchedAt      string                             `json:"fetched_at"`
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
	queryIdentity         *Account
	windowsObservedAt     time.Time
	windowsQueryStartedAt time.Time
	creditRedeemedAt      string
	creditWindowsReset    int
	weeklyIdentity        string
	workspaceMatched      *bool
	memberMatched         *bool
	Warning               *OpenAIUpstreamHealth        `json:"warning,omitempty"`
	UserID                string                       `json:"user_id,omitempty"`
	AccountID             string                       `json:"account_id,omitempty"`
	Email                 string                       `json:"email,omitempty"`
	PlanType              string                       `json:"plan_type,omitempty"`
	RateLimit             *OpenAIRateLimit             `json:"rate_limit,omitempty"`
	RateLimitPresent      bool                         `json:"-"`
	AdditionalRateLimits  []OpenAIAdditionalRateLimit  `json:"additional_rate_limits,omitempty"`
	RateLimitResetCredits *OpenAIRateLimitResetCredits `json:"rate_limit_reset_credits,omitempty"`
	Credits               *OpenAICredits               `json:"credits,omitempty"`
	FetchedAt             int64                        `json:"fetched_at"`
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
	Replayed        bool                    `json:"replayed,omitempty"`
	Code            string                  `json:"code"`
	Credit          *OpenAIQuotaResetCredit `json:"credit,omitempty"`
	WindowsReset    int                     `json:"windows_reset"`
}

// OpenAIQuotaService queries and consumes ChatGPT/Codex rate-limit reset credits
// for OpenAI OAuth accounts. It reuses the privacy client factory so all calls
// flow through the impersonated HTTP client (Cloudflare-friendly TLS fingerprint).
type OpenAIQuotaService struct {
	accountRepo          AccountRepository
	proxyRepo            ProxyRepository
	tokenProvider        *OpenAITokenProvider
	privacyClientFactory PrivacyClientFactory
	referralClient       OpenAIReferralClient
	agentIdentityTaskMu  sync.Mutex
	agentIdentityWS      agentIdentityWSConnectionInvalidator
	// codexPATResetCreditsEnabled 读取全局 PAT 重置额度开关；nil 视为关闭。
	codexPATResetCreditsEnabled func(context.Context) bool
	resetIdempotency            *IdempotencyCoordinator
	resetLocks                  LeaderLockCache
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

// SetCodexPATResetCreditsEnabled injects the global PAT reset-credit capability
// reader. A nil reader keeps the feature disabled for PAT accounts.
func (s *OpenAIQuotaService) SetCodexPATResetCreditsEnabled(reader func(context.Context) bool) {
	if s != nil {
		s.codexPATResetCreditsEnabled = reader
	}
}

// QueryUsage fetches the latest rate-limit/usage snapshot for the given OpenAI
// OAuth account. Returns infraerrors so the handler layer can map them to
// stable error codes / HTTP statuses.
func (s *OpenAIQuotaService) QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsage(ctx, accountID, true)
}

// QueryUsageWindows fetches the authoritative Codex usage windows without the
// additional reset-credit request. Account usage refreshes call this lighter
// variant because they only need window presence and utilization.
func (s *OpenAIQuotaService) QueryUsageWindows(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error) {
	return s.queryUsage(ctx, accountID, false)
}

func (s *OpenAIQuotaService) queryUsage(ctx context.Context, accountID int64, includeResetCreditDetails bool) (*OpenAIQuotaUsage, error) {
	accessToken, chatGPTAccountID, proxyURL, fedRAMP, err := s.prepareUpstreamCall(ctx, accountID)
	if err != nil {
		return nil, err
	}
	identity, err := captureOpenAIQuotaIdentity(ctx, s.accountRepo, accountID, accessToken, chatGPTAccountID, proxyURL, fedRAMP)
	if err != nil {
		return nil, err
	}

	client, err := s.privacyClientFactory(proxyURL)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "failed to build upstream client: %v", err)
	}

	agentIdentity := identity.IsOpenAIAgentIdentity()

	var wirePayload openAIQuotaUsageWire
	for recovered := false; ; {
		wirePayload = openAIQuotaUsageWire{}
		quotaHeaders, expectedTaskID, headerErr := s.buildCodexQuotaIdentityHeaders(ctx, identity, accessToken, chatGPTAccountID, fedRAMP)
		if headerErr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "failed to build upstream authentication: %v", headerErr)
		}
		queryStarted := time.Now().UTC()
		resp, err := s.getQuotaResponse(ctx, client, quotaHeaders, chatGPTUsageURL, identity, "quota")
		if err != nil {
			return nil, err
		}
		if !resp.IsSuccessState() {
			if agentIdentity && !recovered && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, []byte(resp.String())) {
				recovered = true
				if err := ensureAgentIdentityTaskForAccount(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, identity, expectedTaskID); err != nil {
					return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_AUTH_FAILED", "agent identity task recovery failed: %v", err)
				}
				continue
			}
			status := resp.StatusCode
			body := truncate(s.redactQuotaErrorBody(ctx, accountID, resp.String()), 240)
			slog.Warn("openai_quota_query_failed", "account_id", accountID, "status", status, "body", body)
			return nil, observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, "quota", status, resp.Bytes())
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
	payload.creditRedeemedAt, payload.creditWindowsReset, err = s.latestQuotaRedemption(ctx, accountID, openAIResetIdentity(fedRAMP, chatGPTAccountID), payload.weeklyIdentity)
	if err != nil {
		return nil, fmt.Errorf("read confirmed quota redemption: %w", err)
	}
	if !includeResetCreditDetails {
		return &payload, nil
	}
	if !s.canUseResetCredits(ctx, accountID) {
		return &payload, nil
	}
	details, detailsErr := s.queryResetCreditDetails(ctx, client, accessToken, chatGPTAccountID, fedRAMP, accountID, identity)
	if detailsErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		kind := openAIHealthErrorKind(detailsErr)
		if kind == "auth_invalid" || kind == "auth_refresh_required" {
			return nil, detailsErr
		}
		payload.Warning = &OpenAIUpstreamHealth{Kind: kind, Source: "reset_credits", Message: detailsErr.Error()}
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
	}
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
		return nil, ctx.Err()
	}
	if err != nil {
		body, _ := json.Marshal(map[string]any{"error": map[string]string{"message": err.Error()}})
		return nil, observeOpenAIUpstreamResponse(ctx, s.accountRepo, identity, source, 0, body)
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
	return s.cacheResetCreditsSnapshotAt(ctx, accountID, usage.queryIdentity, usage.RateLimitResetCredits, time.Now())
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

// CachePostResetSnapshot persists the observed windows and credit balance with
// their own generation guards, including when only one window actually reset.
func (s *OpenAIQuotaService) CachePostResetSnapshot(ctx context.Context, accountID int64, usage *OpenAIQuotaUsage) error {
	ctx = WithScopedAdminAccountOperation(ctx, "openai.quota.reset")
	if err := scopedAccountIDAccess(ctx, s.accountRepo, accountID, "openai.quota.reset", true); err != nil {
		return err
	}
	if usage != nil {
		if usage.RateLimitPresent && !usage.windowsObservedAt.IsZero() {
			writer, ok := s.accountRepo.(OpenAICodexWhamSnapshotRepository)
			if !ok {
				return fmt.Errorf("account repository does not support monotonic WHAM snapshots")
			}
			updates := buildCodexWhamWindowExtraUpdates(usage, usage.windowsObservedAt, false)
			applied, err := writer.UpdateOpenAICodexWhamSnapshotIfNewer(ctx, accountID, usage.queryIdentity, codexWhamSnapshotGeneration(updates), updates)
			if err != nil {
				return err
			}
			if !applied {
				return errOpenAIQuotaSnapshotRejected
			}
		}
	}
	return s.CacheResetCreditsSnapshot(ctx, accountID, usage)
}

var errOpenAIQuotaSnapshotRejected = infraerrors.Conflict("OPENAI_QUOTA_SNAPSHOT_REJECTED", "Account identity or quota snapshot changed; refresh quota again")

func (s *OpenAIQuotaService) cacheResetCreditsSnapshotAt(ctx context.Context, accountID int64, identity *Account, credits *OpenAIRateLimitResetCredits, observedAt time.Time) error {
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

func (s *OpenAIQuotaService) resetCredit(ctx context.Context, accountID int64, redeemRequestID, expectedIdentity string) (*OpenAIQuotaResetResult, error) {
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
	if expectedIdentity != "" && openAIResetIdentity(fedRAMP, chatGPTAccountID) != expectedIdentity {
		return nil, infraerrors.Conflict("OPENAI_CREDENTIALS_CHANGED", "Account identity changed during reset")
	}
	identity, err := captureOpenAIQuotaIdentity(ctx, s.accountRepo, accountID, accessToken, chatGPTAccountID, proxyURL, fedRAMP)
	if err != nil {
		return nil, err
	}

	client, err := s.privacyClientFactory(proxyURL)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_QUOTA_CLIENT_ERROR", "failed to build upstream client: %v", err)
	}

	callCtx, cancel := context.WithTimeout(ctx, openaiQuotaUpstreamTimeout)
	defer cancel()
	agentIdentity := s.isAgentIdentityAccount(ctx, accountID)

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
			SetBody(map[string]string{"redeem_request_id": redeemRequestID}).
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
	payload.memberIdentity = weeklyQuotaIdentity(identity, chatGPTAccountID)
	payload.requestIdentity = identity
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
	if s == nil || s.accountRepo == nil || s.privacyClientFactory == nil {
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

	// account.Proxy is eager-loaded by accountRepo.GetByID (see
	// repository.accountsToService), so we can read the proxy URL directly
	// instead of round-tripping the DB again. Fall back to proxyRepo only
	// when Proxy isn't pre-populated (defensive — e.g. callers that built
	// the Account by hand).
	if account.ProxyID != nil {
		switch {
		case account.Proxy != nil:
			proxyURL = account.Proxy.URL()
		case s.proxyRepo != nil:
			if proxy, perr := s.proxyRepo.GetByID(ctx, *account.ProxyID); perr == nil && proxy != nil {
				proxyURL = proxy.URL()
			}
		}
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

func (s *OpenAIQuotaService) isAgentIdentityAccount(ctx context.Context, accountID int64) bool {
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
	return account.IsOpenAIAgentIdentity()
}

func (s *OpenAIQuotaService) buildCodexQuotaHeaders(ctx context.Context, accountID int64, accessToken, chatGPTAccountID string, fedRAMP bool) (map[string]string, string, error) {
	headers := buildCodexCommonHeaders(accessToken, chatGPTAccountID, fedRAMP)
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
	headers := buildCodexCommonHeaders(accessToken, chatGPTAccountID, fedRAMP)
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

// buildCodexCommonHeaders sets the request headers expected by the chatgpt.com
// backend so calls succeed past Cloudflare/WASM checks.
func buildCodexCommonHeaders(accessToken, chatGPTAccountID string, fedRAMP bool) map[string]string {
	headers := map[string]string{
		"authorization":      "Bearer " + accessToken,
		"chatgpt-account-id": chatGPTAccountID,
		"openai-beta":        openaiQuotaCodexBeta,
		"oai-language":       openaiQuotaCodexLanguageTag,
		"originator":         openaiQuotaCodexOriginator,
		"accept":             "application/json",
		"sec-fetch-site":     openaiQuotaSecFetchSite,
		"sec-fetch-mode":     openaiQuotaSecFetchMode,
		"sec-fetch-dest":     openaiQuotaSecFetchDest,
		"priority":           "u=4, i",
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
		p := w.UsedPercent
		snap.PrimaryUsedPercent = &p
		ra := int(w.ResetAfterSeconds)
		snap.PrimaryResetAfterSeconds = &ra
		wm := int(w.LimitWindowSeconds / 60)
		snap.PrimaryWindowMinutes = &wm
	}
	if w := rateLimit.SecondaryWindow; w != nil {
		p := w.UsedPercent
		snap.SecondaryUsedPercent = &p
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

	if normalized.Used5hPercent != nil {
		updates[codexWham5hWindowPresentKey] = true
		updates["codex_5h_used_percent"] = *normalized.Used5hPercent
		// WHAM 专写副本：阈值停调恢复判定的唯一百分比来源（头路径不写）。
		updates[codexWham5hUsedPercentKey] = *normalized.Used5hPercent
	}
	if normalized.Reset5hSeconds != nil {
		updates["codex_5h_reset_after_seconds"] = *normalized.Reset5hSeconds
	}
	if normalized.Window5hMinutes != nil {
		updates["codex_5h_window_minutes"] = *normalized.Window5hMinutes
	}
	if normalized.Used7dPercent != nil {
		updates[codexWham7dWindowPresentKey] = true
		updates["codex_7d_used_percent"] = *normalized.Used7dPercent
		// WHAM 专写副本：阈值停调恢复判定的唯一百分比来源（头路径不写）。
		updates[codexWham7dUsedPercentKey] = *normalized.Used7dPercent
	}
	if normalized.Reset7dSeconds != nil {
		updates["codex_7d_reset_after_seconds"] = *normalized.Reset7dSeconds
	}
	if normalized.Window7dMinutes != nil {
		updates["codex_7d_window_minutes"] = *normalized.Window7dMinutes
	}
	if r := codexResetAtRFC3339(now, normalized.Reset5hSeconds); r != nil {
		fiveHour := rateLimit.SecondaryWindow
		if normalized.Used5hPercent == snap.PrimaryUsedPercent {
			fiveHour = rateLimit.PrimaryWindow
		}
		if fiveHour != nil {
			updates["codex_wham_5h_window_seconds"] = fiveHour.LimitWindowSeconds
			updates["codex_wham_5h_reported_reset_at"] = fiveHour.ResetAt
			updates["codex_wham_5h_reset_after_seconds"] = fiveHour.ResetAfterSeconds
			if fiveHour.ResetAt > 0 {
				*r = time.Unix(fiveHour.ResetAt, 0).UTC().Format(time.RFC3339)
			}
		}
		updates["codex_5h_reset_at"] = *r
		updates["codex_wham_5h_reset_at"] = *r
	}
	if r := codexResetAtRFC3339(now, normalized.Reset7dSeconds); r != nil {
		weekly := rateLimit.SecondaryWindow
		if normalized.Used7dPercent == snap.PrimaryUsedPercent {
			weekly = rateLimit.PrimaryWindow
		}
		if weekly != nil {
			updates["codex_wham_7d_window_seconds"] = weekly.LimitWindowSeconds
			updates["codex_wham_7d_reported_reset_at"] = weekly.ResetAt
			updates["codex_wham_7d_reset_after_seconds"] = weekly.ResetAfterSeconds
			if weekly.ResetAt > 0 {
				*r = time.Unix(weekly.ResetAt, 0).UTC().Format(time.RFC3339)
			}
		}
		updates["codex_7d_reset_at"] = *r
		updates["codex_wham_7d_reset_at"] = *r
	}
	if present, _ := updates[codexWham5hWindowPresentKey].(bool); !present {
		clearAbsentCodexWindowExtra(updates, "5h")
	}
	if present, _ := updates[codexWham7dWindowPresentKey].(bool); !present {
		clearAbsentCodexWindowExtra(updates, "7d")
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
