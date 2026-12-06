package service

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/imroc/req/v3"
)

// PrivacyClientFactory creates an HTTP client for privacy API calls.
// Injected from repository layer to avoid import cycles.
type PrivacyClientFactory func(proxyURL string) (*req.Client, error)

// ScopedPrivacyClientFactory creates an isolated HTTP client for privacy/web
// API calls scoped to an account ("acct:<id>") or ephemeral login session
// ("ephemeral:<uuid>").
type ScopedPrivacyClientFactory func(scope, proxyURL string) (*req.Client, error)

func privacyFactoryForScope(scoped ScopedPrivacyClientFactory, fallback PrivacyClientFactory, scope string) PrivacyClientFactory {
	if scoped != nil && strings.TrimSpace(scope) != "" {
		s := strings.TrimSpace(scope)
		return func(proxyURL string) (*req.Client, error) {
			return scoped(s, proxyURL)
		}
	}
	return fallback
}

const (
	openAISettingsURL = "https://chatgpt.com/backend-api/settings/account_user_setting"

	PrivacyModeTrainingOff = "training_off"
	PrivacyModeFailed      = "training_set_failed"
	PrivacyModeCFBlocked   = "training_set_cf_blocked"
)

func shouldSkipOpenAIPrivacyEnsure(extra map[string]any) bool {
	if extra == nil {
		return false
	}
	raw, ok := extra["privacy_mode"]
	if !ok {
		return false
	}
	mode, _ := raw.(string)
	mode = strings.TrimSpace(mode)
	// Only a confirmed success is terminal. Unknown or legacy values must be
	// retried so a newly created account cannot silently remain unprotected.
	return mode == PrivacyModeTrainingOff
}

// disableOpenAITraining calls ChatGPT settings API to turn off "Improve the model for everyone".
// Returns privacy_mode value: "training_off" on success, "cf_blocked" / "failed" on failure.
func disableOpenAITraining(ctx context.Context, clientFactory PrivacyClientFactory, accessToken, proxyURL string) string {
	if accessToken == "" || clientFactory == nil {
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	client, err := clientFactory(proxyURL)
	if err != nil {
		slog.Warn("openai_privacy_client_error", "error", err.Error())
		return PrivacyModeFailed
	}

	resp, err := client.R().
		SetContext(ctx).
		SetHeader("Authorization", "Bearer "+accessToken).
		SetHeader("Origin", "https://chatgpt.com").
		SetHeader("Referer", "https://chatgpt.com/").
		SetHeader("Accept", "application/json").
		SetHeader("sec-fetch-mode", "cors").
		SetHeader("sec-fetch-site", "same-origin").
		SetHeader("sec-fetch-dest", "empty").
		SetQueryParam("feature", "training_allowed").
		SetQueryParam("value", "false").
		Patch(openAISettingsURL)

	if err != nil {
		slog.Warn("openai_privacy_request_error", "error", err.Error())
		return PrivacyModeFailed
	}

	if resp.StatusCode == 403 || resp.StatusCode == 503 {
		body := resp.String()
		if isCloudflareChallengeResponse(resp.Header.Get("cf-mitigated"), body) {
			slog.Warn("openai_privacy_cf_blocked", "status", resp.StatusCode)
			return PrivacyModeCFBlocked
		}
	}

	if !resp.IsSuccessState() {
		slog.Warn("openai_privacy_failed", "status", resp.StatusCode, "body", truncate(resp.String(), 200))
		return PrivacyModeFailed
	}

	slog.Info("openai_privacy_training_disabled")
	return PrivacyModeTrainingOff
}

// isCloudflareChallengeResponse 判断 chatgpt.com 返回的是否为 Cloudflare 质询/拦截页。
// 优先看 cf-mitigated 响应头（质询时为 "challenge"），再回退到正文关键字。
func isCloudflareChallengeResponse(cfMitigated, body string) bool {
	if strings.EqualFold(strings.TrimSpace(cfMitigated), "challenge") {
		return true
	}
	return strings.Contains(body, "cloudflare") || strings.Contains(body, "cf-") || strings.Contains(body, "Just a moment")
}

const (
	OpenAISubscriptionSourceSubscriptions      = "subscriptions_active_until"
	OpenAISubscriptionSourceEntitlementRenews  = "entitlement_renews_at"
	OpenAISubscriptionSourceEntitlementExpires = "entitlement_expires_at"
	OpenAISubscriptionSourceIDToken            = "id_token_active_until"

	OpenAISubscriptionCheckStatusOK          = "ok"
	OpenAISubscriptionCheckStatusFailed      = "failed"
	OpenAISubscriptionCheckStatusCFBlocked   = "cf_blocked"
	OpenAISubscriptionCheckStatusRateLimited = "rate_limited"
	OpenAISubscriptionCheckStatusDeactivated = "deactivated"
)

type chatGPTWebCallStatus string

const (
	chatGPTWebOK           chatGPTWebCallStatus = "ok"
	chatGPTWebCFBlocked    chatGPTWebCallStatus = "cf_blocked"
	chatGPTWebRateLimited  chatGPTWebCallStatus = "rate_limited"
	chatGPTWebUnauthorized chatGPTWebCallStatus = "unauthorized"
	chatGPTWebForbidden    chatGPTWebCallStatus = "forbidden"
	chatGPTWebNotFound     chatGPTWebCallStatus = "not_found"
	chatGPTWebEmpty        chatGPTWebCallStatus = "empty"
	chatGPTWebFailed       chatGPTWebCallStatus = "failed"
)

type chatGPTWebCallResult struct {
	Status  chatGPTWebCallStatus
	RetryAt time.Time
}

func (r chatGPTWebCallResult) blocksEgress() bool {
	return r.Status == chatGPTWebCFBlocked || r.Status == chatGPTWebRateLimited
}

func (r chatGPTWebCallResult) nextAtAtLeast(base time.Time) time.Time {
	if r.RetryAt.After(base) {
		return r.RetryAt
	}
	return base
}

func maxRetryAt(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// ChatGPTAccountInfo contains the selected accounts/check record.
type ChatGPTAccountInfo struct {
	PlanType                  string
	AccountID                 string
	Structure                 string
	WorkspaceRole             string
	SubscriptionExpiresAt     string
	SubscriptionExpiresSource string
	WillRenew                 *bool
	MatchedByAccountID        bool
	MissingTargetAccount      bool
	Deactivated               bool
}

var (
	chatGPTAccountsCheckURL = "https://chatgpt.com/backend-api/accounts/check/v4-2023-04-27"
	chatGPTSubscriptionsURL = "https://chatgpt.com/backend-api/subscriptions"
)

func fetchChatGPTAccountCheck(ctx context.Context, factory PrivacyClientFactory, accessToken, proxyURL, targetAccountID string, clock func() time.Time) (ChatGPTAccountInfo, chatGPTWebCallResult) {
	var payload struct {
		Accounts map[string]map[string]any `json:"accounts"`
	}
	call := fetchChatGPTWebJSON(ctx, factory, accessToken, proxyURL, chatGPTAccountsCheckURL, "", &payload, clock)
	if call.Status != chatGPTWebOK {
		return ChatGPTAccountInfo{}, call
	}
	if payload.Accounts == nil {
		call.Status = chatGPTWebFailed
		return ChatGPTAccountInfo{}, call
	}
	accounts := payload.Accounts
	if targetAccountID = strings.TrimSpace(targetAccountID); targetAccountID != "" {
		key, acct := targetAccountID, accounts[targetAccountID]
		if acct == nil || !strings.EqualFold(chatGPTAccountObjectID(acct, key), targetAccountID) {
			acct = nil
			for candidateKey, candidate := range accounts {
				if strings.EqualFold(chatGPTAccountObjectID(candidate, ""), targetAccountID) {
					key, acct = candidateKey, candidate
					break
				}
			}
		}
		if acct == nil {
			return ChatGPTAccountInfo{MissingTargetAccount: len(accounts) > 0}, call
		}
		info := extractChatGPTAccountInfo(acct, key)
		info.MatchedByAccountID = true
		return info, call
	}

	// An unambiguous personal candidate can fill a missing plan for legacy tokens.
	// Workspace and billing fields always require an exact target.
	var fallback ChatGPTAccountInfo
	now := time.Now()
	for key, acct := range accounts {
		if !isUsableChatGPTAccountCandidate(acct, now) {
			continue
		}
		info := extractChatGPTAccountInfo(acct, key)
		if info.Structure == "workspace" {
			continue
		}
		if fallback.AccountID != "" {
			return ChatGPTAccountInfo{}, call
		}
		fallback = ChatGPTAccountInfo{AccountID: info.AccountID, PlanType: info.PlanType}
	}
	return ChatGPTAccountInfo{PlanType: fallback.PlanType}, call
}

type chatGPTSubscriptionDetails struct {
	PlanType    string         `json:"plan_type"`
	ActiveUntil string         `json:"active_until"`
	WillRenew   *bool          `json:"will_renew"`
	ID          string         `json:"id"`
	Entitlement map[string]any `json:"entitlement"`
	Source      string         `json:"-"`
}

func fetchChatGPTSubscriptionDetails(ctx context.Context, factory PrivacyClientFactory, accessToken, proxyURL, accountID string, clock func() time.Time) (chatGPTSubscriptionDetails, chatGPTWebCallResult) {
	var details *chatGPTSubscriptionDetails
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return chatGPTSubscriptionDetails{}, chatGPTWebCallResult{Status: chatGPTWebFailed}
	}
	call := fetchChatGPTWebJSON(ctx, factory, accessToken, proxyURL, chatGPTSubscriptionsURL, accountID, &details, clock)
	if call.Status != chatGPTWebOK {
		return chatGPTSubscriptionDetails{}, call
	}
	if details == nil || (details.ActiveUntil == "" && details.PlanType == "" && details.WillRenew == nil && details.ID == "" && len(details.Entitlement) == 0) {
		call.Status = chatGPTWebEmpty
		return chatGPTSubscriptionDetails{}, call
	}
	switch {
	case strings.TrimSpace(details.ActiveUntil) == "":
		details.ActiveUntil, details.Source = extractEntitlementPeriod(details.Entitlement)
	case validOpenAISubscriptionTime(details.ActiveUntil):
		details.Source = OpenAISubscriptionSourceSubscriptions
	default:
		details.ActiveUntil = ""
	}
	return *details, call
}

func fetchChatGPTWebJSON(ctx context.Context, factory PrivacyClientFactory, accessToken, proxyURL, url, accountID string, result any, clock func() time.Time) chatGPTWebCallResult {
	call := chatGPTWebCallResult{Status: chatGPTWebFailed}
	if accessToken == "" || factory == nil {
		return call
	}
	client, err := factory(proxyURL)
	if err != nil {
		slog.Debug("chatgpt_subscription_client_error", "error", err)
		return call
	}

	// The persisted schedule handles retries, including Cloudflare and Retry-After.
	resp, err := readReqResponse(httpclient.WithSingleReadAttempt(ctx), 15*time.Second, func(attemptCtx context.Context) (*req.Response, error) {
		request := client.R().SetRetryCount(0).
			SetContext(attemptCtx).
			SetHeader("Authorization", "Bearer "+accessToken).
			SetHeader("Origin", "https://chatgpt.com").
			SetHeader("Referer", "https://chatgpt.com/").
			SetHeader("Accept", "application/json").
			SetSuccessResult(result)
		if accountID != "" {
			request.SetHeader("chatgpt-account-id", accountID).SetQueryParam("account_id", accountID)
		}
		return request.Get(url)
	})
	if resp == nil || resp.Response == nil {
		return call
	}
	receivedAt := time.Now()
	if clock != nil {
		receivedAt = clock()
	}
	if retryAt := parseRetryAfterResetTime(resp.Header, receivedAt); retryAt != nil && retryAt.After(receivedAt) {
		call.RetryAt = retryAt.UTC()
	}
	switch {
	case (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable) && isCloudflareChallengeResponse(resp.Header.Get("cf-mitigated"), resp.String()):
		call.Status = chatGPTWebCFBlocked
	case resp.StatusCode == http.StatusTooManyRequests:
		call.Status = chatGPTWebRateLimited
	case resp.StatusCode == http.StatusUnauthorized:
		call.Status = chatGPTWebUnauthorized
	case resp.StatusCode == http.StatusForbidden:
		call.Status = chatGPTWebForbidden
	case resp.StatusCode == http.StatusNotFound:
		call.Status = chatGPTWebNotFound
	case resp.IsSuccessState() && strings.TrimSpace(resp.String()) == "":
		call.Status = chatGPTWebEmpty
	case err == nil && resp.IsSuccessState():
		call.Status = chatGPTWebOK
	}
	return call
}

func extractChatGPTAccountInfo(acct map[string]any, fallbackID string) ChatGPTAccountInfo {
	account, _ := acct["account"].(map[string]any)
	info := ChatGPTAccountInfo{AccountID: chatGPTAccountObjectID(acct, fallbackID)}
	if isChatGPTAccountExplicitlyDeactivated(acct) || isChatGPTAccountExplicitlyDeactivated(account) {
		info.Deactivated = true
		return info
	}
	info.PlanType = extractPlanType(acct)
	info.Structure, _ = account["structure"].(string)
	switch info.Structure {
	case "workspace":
		info.WorkspaceRole, _ = account["account_user_role"].(string)
	case "personal":
	default:
		info.Structure = ""
	}
	lastSubscription, _ := acct["last_active_subscription"].(map[string]any)
	if willRenew, ok := lastSubscription["will_renew"].(bool); ok {
		info.WillRenew = &willRenew
	}
	entitlement, _ := acct["entitlement"].(map[string]any)
	info.SubscriptionExpiresAt, info.SubscriptionExpiresSource = extractEntitlementPeriod(entitlement)
	return info
}

// chatGPTAccountObjectID 取单个 account 对象的账号标识。
// accounts 的 map key 有时是 "default" 这类别名，所以优先读 account.account_id。
func chatGPTAccountObjectID(acct map[string]any, fallbackID string) string {
	if account, ok := acct["account"].(map[string]any); ok {
		if value, exists := account["account_id"]; exists {
			id, _ := value.(string)
			return strings.TrimSpace(id)
		}
	}
	return strings.TrimSpace(fallbackID)
}

// extractPlanType 从单个 account 对象中提取 plan_type
func extractPlanType(acct map[string]any) string {
	if account, ok := acct["account"].(map[string]any); ok {
		if planType, ok := account["plan_type"].(string); ok && planType != "" {
			return planType
		}
	}
	if entitlement, ok := acct["entitlement"].(map[string]any); ok {
		if subPlan, ok := entitlement["subscription_plan"].(string); ok && subPlan != "" {
			return subPlan
		}
	}
	return ""
}

func isUsableChatGPTAccountCandidate(acct map[string]any, now time.Time) bool {
	if acct == nil || hasChatGPTAccountDeactivatedMarker(acct) {
		return false
	}
	if account, ok := acct["account"].(map[string]any); ok && hasChatGPTAccountDeactivatedMarker(account) {
		return false
	}

	expiresAt := extractEntitlementExpiresAt(acct)
	if expiresAt == "" {
		return true
	}
	expiry, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return true
	}
	return expiry.After(now)
}

func isChatGPTAccountExplicitlyDeactivated(obj map[string]any) bool {
	if value, ok := obj["is_deactivated"].(bool); ok && value {
		return true
	}
	return false
}

func hasChatGPTAccountDeactivatedMarker(obj map[string]any) bool {
	for _, key := range []string{"deactivated", "is_deactivated", "disabled", "is_disabled"} {
		if value, ok := obj[key].(bool); ok && value {
			return true
		}
	}
	for _, key := range []string{"deactivated_at", "disabled_at", "deleted_at"} {
		if value, ok := obj[key].(string); ok && strings.TrimSpace(value) != "" {
			return true
		}
	}
	for _, key := range []string{"status", "state"} {
		value, _ := obj[key].(string)
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "deactivated", "disabled", "deleted", "inactive", "suspended":
			return true
		}
	}
	return false
}

func extractEntitlementExpiresAt(acct map[string]any) string {
	entitlement, _ := acct["entitlement"].(map[string]any)
	ea, _ := entitlement["expires_at"].(string)
	return ea
}

func extractEntitlementPeriod(entitlement map[string]any) (string, string) {
	for _, key := range []string{"cancels_at", "renews_at", "expires_at"} {
		value, _ := entitlement[key].(string)
		if validOpenAISubscriptionTime(value) {
			if key == "expires_at" {
				return value, OpenAISubscriptionSourceEntitlementExpires
			}
			return value, OpenAISubscriptionSourceEntitlementRenews
		}
	}
	return "", ""
}

func validOpenAISubscriptionTime(value string) bool {
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("...(%d more)", len(s)-n)
}
