package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestOpenAISubscriptionChainA2(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	const (
		activeUntil = "2026-12-08T00:01:09+00:00"
		cancelsAt   = "2026-12-08T00:01:00Z"
		renewsAt    = "2026-12-08T00:00:00Z"
		expiresAt   = "2026-12-08T06:00:00Z"
	)
	for _, tc := range []struct {
		name, role, structure, plan, target, expiry, source, status                      string
		deactivated, pat, subscriptionForbidden, subscriptionNotFound, callsSubscription bool
		renewal, wantRenewal                                                             any
	}{
		{name: "owner", role: "account-owner", structure: "workspace", plan: "team", expiry: activeUntil, source: OpenAISubscriptionSourceSubscriptions, renewal: true, wantRenewal: true, callsSubscription: true},
		{name: "member cancels", role: "account-member", structure: "workspace", plan: "team", expiry: activeUntil, source: OpenAISubscriptionSourceSubscriptions, renewal: false, wantRenewal: false, callsSubscription: true},
		{name: "forbidden falls back to cancellation", role: "account-member", structure: "workspace", plan: "team", expiry: cancelsAt, source: OpenAISubscriptionSourceEntitlementRenews, wantRenewal: false, callsSubscription: true, subscriptionForbidden: true},
		{name: "personal clears stale role", role: "account-owner", structure: "personal", plan: "plus", expiry: activeUntil, source: OpenAISubscriptionSourceSubscriptions, wantRenewal: false, callsSubscription: true},
		{name: "deactivated", structure: "workspace", plan: "team", deactivated: true, status: OpenAISubscriptionCheckStatusDeactivated},
		{name: "missing target", structure: "workspace", plan: "team", target: "removed-member", status: OpenAISubscriptionCheckStatusDeactivated, callsSubscription: true, subscriptionNotFound: true},
		{name: "confirmed free", structure: "personal", plan: "free"},
		{name: "PAT", pat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var accountCalls, subscriptionCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				require.Equal(t, "Bearer bearer", r.Header.Get("Authorization"))
				switch r.URL.Path {
				case "/backend-api/accounts/check/v4-2023-04-27":
					accountCalls.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{"accounts": map[string]any{
						"other": map[string]any{"account": map[string]any{"plan_type": "pro", "is_default": true}},
						"default": map[string]any{
							"account":                  map[string]any{"account_id": "WORKSPACE", "plan_type": tc.plan, "structure": tc.structure, "account_user_role": tc.role, "is_deactivated": tc.deactivated},
							"entitlement":              map[string]any{"cancels_at": cancelsAt, "renews_at": renewsAt, "expires_at": expiresAt},
							"last_active_subscription": map[string]any{"will_renew": false},
						},
					}})
				case "/backend-api/subscriptions":
					subscriptionCalls.Add(1)
					target := tc.target
					if target == "" {
						target = "workspace"
					}
					require.Equal(t, target, r.Header.Get("chatgpt-account-id"))
					require.Equal(t, target, r.URL.Query().Get("account_id"))
					if tc.subscriptionForbidden {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					if tc.subscriptionNotFound {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"active_until": activeUntil, "will_renew": tc.renewal})
				default:
					t.Errorf("unexpected web request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			target := tc.target
			if target == "" {
				target = "workspace"
			}
			account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
				"chatgpt_account_id": target, "workspace_structure": "workspace", "workspace_role": "old-role",
				"subscription_expires_at": expiresAt, "subscription_expires_source": OpenAISubscriptionSourceEntitlementExpires,
				"subscription_will_renew": true, "subscription_fail_count": 9,
			}}
			if tc.pat {
				account.Credentials[openAIAuthModeCredentialKey] = OpenAIAuthModePersonalAccessToken
			}
			info := &OpenAITokenInfo{AccessToken: "bearer"}
			syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", now)
			if tc.pat {
				require.Zero(t, accountCalls.Load())
				require.Zero(t, subscriptionCalls.Load())
				require.Empty(t, info.SubscriptionCheckStatus)
				return
			}
			require.EqualValues(t, 1, accountCalls.Load())
			require.Equal(t, tc.callsSubscription, subscriptionCalls.Load() == 1)
			status := tc.status
			if status == "" {
				status = OpenAISubscriptionCheckStatusOK
			}
			credentials := mergeOpenAIRefreshCredentials(account.Credentials, info, nil)
			require.Equal(t, status, credentials["subscription_check_status"])
			require.Equal(t, now.Format(time.RFC3339), credentials["subscription_checked_at"])
			require.Zero(t, credentials["subscription_fail_count"])
			if tc.expiry == "" {
				require.NotContains(t, credentials, "subscription_expires_at")
				require.NotContains(t, credentials, "subscription_expires_source")
				require.NotContains(t, credentials, "subscription_will_renew")
			} else {
				require.Equal(t, tc.expiry, credentials["subscription_expires_at"])
				require.Equal(t, tc.source, credentials["subscription_expires_source"])
				require.Equal(t, tc.wantRenewal, credentials["subscription_will_renew"])
			}
			if status == OpenAISubscriptionCheckStatusDeactivated {
				require.NotContains(t, credentials, "workspace_structure")
			} else {
				require.Equal(t, tc.structure, credentials["workspace_structure"])
			}
			if tc.structure == "workspace" && tc.role != "" && status == OpenAISubscriptionCheckStatusOK {
				require.Equal(t, tc.role, credentials["workspace_role"])
			} else {
				require.NotContains(t, credentials, "workspace_role")
			}
			if tc.plan == "free" {
				require.Equal(t, "free", info.PlanType)
			}
			if status == OpenAISubscriptionCheckStatusOK {
				require.Equal(t, tc.plan, credentials["plan_type"])
			}
		})
	}
}

func TestOpenAISubscriptionDistinguishesMissingAccountsFromFailedChecks(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	const expiry = "2026-12-07T00:00:00Z"
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "target", "workspace_role": "account-member", "subscription_expires_at": expiry,
	}}
	for _, tc := range []struct {
		name, accounts, subscription, wantStatus string
		code                                     int
		clearRole, clearExpiry                   bool
	}{
		{"empty list and not found", `{"accounts":{}}`, "", OpenAISubscriptionCheckStatusFailed, 404, false, false},
		{"missing and not found", `{"accounts":{"other":{}}}`, "", OpenAISubscriptionCheckStatusDeactivated, 404, true, true},
		{"missing and forbidden", `{"accounts":{"other":{}}}`, "", OpenAISubscriptionCheckStatusFailed, 403, false, false},
		{"missing and empty object", `{"accounts":{"other":{}}}`, `{}`, OpenAISubscriptionCheckStatusFailed, 200, false, false},
		{"missing and empty body", `{"accounts":{"other":{}}}`, "", OpenAISubscriptionCheckStatusFailed, 200, false, false},
		{"missing and free", `{"accounts":{"other":{}}}`, `{"plan_type":"free"}`, OpenAISubscriptionCheckStatusOK, 200, true, true},
		{"missing and upstream error", `{"accounts":{"other":{}}}`, "", OpenAISubscriptionCheckStatusFailed, 503, false, false},
		{"missing and only renewal flag", `{"accounts":{"other":{}}}`, `{"will_renew":false}`, OpenAISubscriptionCheckStatusFailed, 200, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "accounts/check") {
					_, _ = w.Write([]byte(tc.accounts))
					return
				}
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.subscription))
			}))
			defer server.Close()
			info := &OpenAITokenInfo{AccessToken: "bearer"}
			syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", now)
			require.Equal(t, tc.wantStatus, info.SubscriptionCheckStatus)
			require.Equal(t, tc.clearRole, info.ClearWorkspaceRole)
			require.Equal(t, tc.clearExpiry, info.ClearSubscriptionExpiresAt)
			if tc.name == "missing and only renewal flag" {
				require.NotNil(t, info.SubscriptionWillRenew)
				require.False(t, *info.SubscriptionWillRenew)
			}
			if tc.clearExpiry {
				require.Equal(t, now.Add(24*time.Hour).Format(time.RFC3339), info.SubscriptionNextCheckAt)
			} else {
				require.Empty(t, info.SubscriptionCheckedAt)
				require.Equal(t, now.Add(time.Hour).Format(time.RFC3339), info.SubscriptionNextCheckAt)
			}
		})
	}
}

func TestOpenAISubscriptionSuccessfulReadDoesNotUseJWTExpiry(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ name, accounts, subscription string }{
		{"accounts check succeeded", `{"accounts":{"target":{"account":{"plan_type":"plus"}}}}`, `{}`},
		{"billing succeeded", "", `{"will_renew":false}`},
		{"empty accounts list reached", `{"accounts":{}}`, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "accounts/check") {
					if tc.accounts == "" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = w.Write([]byte(tc.accounts))
					return
				}
				_, _ = w.Write([]byte(tc.subscription))
			}))
			defer server.Close()
			info := &OpenAITokenInfo{AccessToken: "bearer", ChatGPTAccountID: "target", IDTokenSubscriptionActiveUntil: "2026-12-27T00:00:00Z"}
			syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, nil, "", now)
			require.Empty(t, info.SubscriptionExpiresAt)
			require.Empty(t, info.SubscriptionExpiresSource)
			require.Empty(t, info.SubscriptionCheckedAt)
			require.Equal(t, OpenAISubscriptionCheckStatusFailed, info.SubscriptionCheckStatus)
			if tc.subscription == `{"will_renew":false}` {
				merged := mergeOpenAIRefreshCredentials(map[string]any{"subscription_will_renew": true}, info, nil)
				require.Equal(t, false, merged["subscription_will_renew"])
			}
		})
	}
}

func TestOpenAISubscriptionPartialAccountCheckKeepsLastSuccessfulObservation(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 123456789, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "accounts/check") {
			_, _ = w.Write([]byte(`{"accounts":{"target":{"account":{"structure":"workspace","account_user_role":"account-member"},"last_active_subscription":{"will_renew":false}}}}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	const previousCheck = "2026-12-05T00:00:00Z"
	const expiry = "2026-12-05T01:00:00Z"
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "target", "subscription_checked_at": previousCheck, "subscription_expires_at": expiry,
		"subscription_expires_source": OpenAISubscriptionSourceSubscriptions, "subscription_will_renew": true,
		"workspace_role": "account-owner", "workspace_structure": "personal",
	}}
	info := &OpenAITokenInfo{AccessToken: "bearer"}
	syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", now)
	credentials := mergeOpenAIRefreshCredentials(account.Credentials, info, nil)
	require.Equal(t, previousCheck, credentials["subscription_checked_at"])
	require.Equal(t, expiry, credentials["subscription_expires_at"])
	require.Equal(t, OpenAISubscriptionSourceSubscriptions, credentials["subscription_expires_source"])
	require.Equal(t, OpenAISubscriptionCheckStatusFailed, credentials["subscription_check_status"])
	require.Equal(t, now.Add(time.Hour).Format(time.RFC3339Nano), credentials["subscription_next_check_at"])
	require.Equal(t, 1, credentials["subscription_fail_count"])
	require.Equal(t, "account-member", credentials["workspace_role"])
	require.Equal(t, "workspace", credentials["workspace_structure"])
	require.Equal(t, false, credentials["subscription_will_renew"])
}

func TestOpenAISubscriptionCheckSchedule(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 123456789, time.UTC)
	renewTrue := true
	renewFalse := false

	// Pre-expiry: long steps clamp strictly at expiry so checks never overshoot E.
	for _, tc := range []struct {
		name      string
		remaining time.Duration
		willRenew *bool
		want      time.Duration
	}{
		{"over_72h", 73 * time.Hour, &renewTrue, 24 * time.Hour},
		{"at_72h", 72 * time.Hour, &renewTrue, 12 * time.Hour},
		{"at_12h", 12 * time.Hour, &renewTrue, 12 * time.Hour},
		{"within_12h_clamped_to_expiry", 4*time.Hour + 15*time.Minute + 27*time.Second, &renewTrue, 4*time.Hour + 15*time.Minute + 27*time.Second},
		{"within_12h_non_renew_still_clamped_to_expiry", 4 * time.Hour, &renewFalse, 4 * time.Hour},
		{"one_second_before_expiry", time.Second, &renewTrue, time.Second},
		{"at_expiry_auto_renew", 0, &renewTrue, 30 * time.Minute},
		{"at_expiry_non_renew", 0, &renewFalse, 24 * time.Hour},
		{"at_expiry_unknown_renew", 0, nil, 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &OpenAITokenInfo{
				SubscriptionExpiresAt: now.Add(tc.remaining).Format(time.RFC3339Nano),
				SubscriptionWillRenew: tc.willRenew,
			}
			gotDelay, gotStep := nextOpenAISubscriptionCheck(info, nil, now, false)
			require.Equal(t, tc.want, gotDelay)
			require.Zero(t, gotStep)
		})
	}
	gotDelay, gotStep := nextOpenAISubscriptionCheck(&OpenAITokenInfo{}, nil, now, false)
	require.Equal(t, 24*time.Hour, gotDelay)
	require.Zero(t, gotStep)

	// Auto-renew post-expiry lifecycle: 30m inside [E, E+3h), then 6h -> 24h after E+3h.
	expiryBase := time.Date(2026, 12, 6, 3, 45, 20, 0, time.UTC)
	expiredStr := expiryBase.Format(time.RFC3339)
	account := &Account{Credentials: map[string]any{}}
	cursor := expiryBase
	expected := []struct {
		delay time.Duration
		step  int
	}{
		{30 * time.Minute, 0}, // E + 0m
		{30 * time.Minute, 0}, // E + 30m
		{30 * time.Minute, 0}, // E + 1h00m
		{30 * time.Minute, 0}, // E + 1h30m
		{30 * time.Minute, 0}, // E + 2h00m
		{30 * time.Minute, 0}, // E + 2h30m
		{6 * time.Hour, 1},    // E + 3h00m (first check at/after H)
		{24 * time.Hour, 2},   // E + 9h00m
		{24 * time.Hour, 2},   // E + 33h00m
	}
	for idx, want := range expected {
		info := &OpenAITokenInfo{SubscriptionExpiresAt: expiredStr, SubscriptionWillRenew: &renewTrue}
		got, step := nextOpenAISubscriptionCheck(info, account, cursor, false)
		require.Equal(t, want.delay, got, "iteration %d at +%s", idx, cursor.Sub(expiryBase))
		require.Equal(t, want.step, step, "iteration %d at +%s", idx, cursor.Sub(expiryBase))
		info.SubscriptionPostExpiryChecks = step
		setOpenAISubscriptionSuccess(info, cursor, got, OpenAISubscriptionCheckStatusOK)
		require.Equal(t, cursor.Format(time.RFC3339Nano), info.SubscriptionCheckedAt)
		account.Credentials, _ = openAISubscriptionCredentialPatch(info)
		cursor = cursor.Add(got)
	}

	// Observing a renewed future expiry immediately exits the fast window and restores 24h.
	renewedExpiry := expiryBase.AddDate(0, 1, 0).Format(time.RFC3339)
	renewedInfo := &OpenAITokenInfo{SubscriptionExpiresAt: renewedExpiry, SubscriptionWillRenew: &renewTrue}
	got, step := nextOpenAISubscriptionCheck(renewedInfo, account, expiryBase.Add(30*time.Minute), false)
	require.Equal(t, 24*time.Hour, got)
	require.Zero(t, step)

	// Retry-After pushing a check from inside [E, E+3h) to after E+3h advances cleanly to 6h, then 24h.
	account = &Account{Credentials: map[string]any{}}
	retryNow := expiryBase.Add(30 * time.Minute)
	infoRetry := &OpenAITokenInfo{SubscriptionExpiresAt: expiredStr, SubscriptionWillRenew: &renewTrue}
	got, step = nextOpenAISubscriptionCheck(infoRetry, account, retryNow, false)
	require.Equal(t, 30*time.Minute, got)
	require.Zero(t, step)
	setOpenAISubscriptionSuccess(infoRetry, retryNow, 4*time.Hour, OpenAISubscriptionCheckStatusOK)
	account.Credentials, _ = openAISubscriptionCredentialPatch(infoRetry)
	retryNow = retryNow.Add(4 * time.Hour) // E + 4h30m (>= E+3h)
	got, step = nextOpenAISubscriptionCheck(&OpenAITokenInfo{SubscriptionExpiresAt: expiredStr, SubscriptionWillRenew: &renewTrue}, account, retryNow, false)
	require.Equal(t, 6*time.Hour, got)
	require.Equal(t, 1, step)
	infoRetry2 := &OpenAITokenInfo{SubscriptionExpiresAt: expiredStr, SubscriptionWillRenew: &renewTrue, SubscriptionPostExpiryChecks: step}
	setOpenAISubscriptionSuccess(infoRetry2, retryNow, got, OpenAISubscriptionCheckStatusOK)
	account.Credentials, _ = openAISubscriptionCredentialPatch(infoRetry2)
	retryNow = retryNow.Add(got)
	got, step = nextOpenAISubscriptionCheck(&OpenAITokenInfo{SubscriptionExpiresAt: expiredStr, SubscriptionWillRenew: &renewTrue}, account, retryNow, false)
	require.Equal(t, 24*time.Hour, got)
	require.Equal(t, 2, step)

	// Failure backoff stays 1h -> 6h -> 24h -> 24h.
	for i, delay := range []time.Duration{time.Hour, 6 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		account.Credentials["subscription_fail_count"] = i
		info := &OpenAITokenInfo{}
		setOpenAISubscriptionFailure(info, account, now, chatGPTWebCallResult{}, false)
		require.Equal(t, now.Add(delay).Format(time.RFC3339Nano), info.SubscriptionNextCheckAt)
		require.Equal(t, i+1, info.SubscriptionFailCount)
	}
}

func TestOpenAISubscriptionLegacyScheduleReadTimeSelfHeal(t *testing.T) {
	// Exact production #41 scenario: checked at 07:29:53 SGT (23:29:53Z), expiry 11:45:20 SGT (03:45:20Z),
	// legacy 12h schedule overshot to 19:29:53 SGT (11:29:53Z).
	checkedAt := time.Date(2026, 12, 12, 23, 29, 53, 403181138, time.UTC)
	expiry := time.Date(2026, 12, 13, 3, 45, 20, 0, time.UTC)
	legacyOvershotNext := checkedAt.Add(12 * time.Hour)

	makeLegacy := func(next time.Time, status string, failCount int, willRenew bool) *Account {
		return &Account{
			ID:       41,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token":                "bearer",
				"chatgpt_account_id":          "workspace",
				"plan_type":                   "team",
				"subscription_expires_at":     expiry.Format(time.RFC3339),
				"subscription_expires_source": OpenAISubscriptionSourceSubscriptions,
				"subscription_will_renew":     willRenew,
				"subscription_checked_at":     checkedAt.Format(time.RFC3339Nano),
				"subscription_next_check_at":  next.Format(time.RFC3339Nano),
				"subscription_check_status":   status,
				"subscription_fail_count":     failCount,
			},
		}
	}

	t.Run("legacy_12h_overshoot_becomes_due_at_expiry", func(t *testing.T) {
		acc := makeLegacy(legacyOvershotNext, OpenAISubscriptionCheckStatusOK, 0, true)
		require.False(t, isOpenAISubscriptionCheckDue(acc, expiry.Add(-time.Second)))
		require.True(t, isOpenAISubscriptionCheckDue(acc, expiry))
		require.True(t, isOpenAISubscriptionCheckDue(acc, time.Date(2026, 12, 13, 6, 10, 0, 0, time.UTC)))
	})

	t.Run("retry_after_extended_schedule_is_preserved", func(t *testing.T) {
		acc := makeLegacy(checkedAt.Add(30*time.Hour), OpenAISubscriptionCheckStatusOK, 0, true)
		require.False(t, isOpenAISubscriptionCheckDue(acc, expiry.Add(2*time.Hour)))
	})

	t.Run("partial_entitlement_fallback_schedule_is_not_tightened", func(t *testing.T) {
		// If /subscriptions failed with 503 + Retry-After: 7200 and accounts/check provided
		// entitlement_renews_at, next_check_at may still equal checkedAt+12h while carrying an
		// implicit Retry-After; do not tighten non-subscriptions_active_until legacy records.
		acc := makeLegacy(legacyOvershotNext, OpenAISubscriptionCheckStatusOK, 0, true)
		acc.Credentials["subscription_expires_source"] = OpenAISubscriptionSourceEntitlementRenews
		require.False(t, isOpenAISubscriptionCheckDue(acc, expiry.Add(30*time.Minute)))
	})

	t.Run("partial_429_without_retry_after_enforces_1h_persisted_cooldown_for_oauth_refresh", func(t *testing.T) {
		inWindowNow := expiry.Add(15 * time.Minute)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "accounts/check") {
				_ = json.NewEncoder(w).Encode(map[string]any{"accounts": map[string]any{
					"workspace": map[string]any{
						"account":                  map[string]any{"account_id": "workspace", "plan_type": "team", "structure": "workspace", "account_user_role": "account-owner"},
						"entitlement":              map[string]any{"renews_at": expiry.Format(time.RFC3339)},
						"last_active_subscription": map[string]any{"will_renew": true},
					},
				}})
				return
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer server.Close()

		info := &OpenAITokenInfo{AccessToken: "bearer", ChatGPTAccountID: "workspace"}
		acc := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace"}}
		syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, acc, "", inWindowNow)
		require.Equal(t, OpenAISubscriptionCheckStatusOK, info.SubscriptionCheckStatus)
		require.Equal(t, inWindowNow.Add(time.Hour).Format(time.RFC3339Nano), info.SubscriptionNextCheckAt)
		acc.Credentials = mergeOpenAIRefreshCredentials(acc.Credentials, info, nil)
		require.False(t, isOpenAISubscriptionCheckDue(acc, inWindowNow.Add(30*time.Minute)))
		require.True(t, isOpenAISubscriptionCheckDue(acc, inWindowNow.Add(time.Hour)))
	})

	t.Run("partial_429_with_preserved_subscriptions_source_keeps_1h_cooldown", func(t *testing.T) {
		inWindowNow := expiry.Add(15 * time.Minute)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "accounts/check") {
				_ = json.NewEncoder(w).Encode(map[string]any{"accounts": map[string]any{
					"workspace": map[string]any{
						"account":                  map[string]any{"account_id": "workspace", "plan_type": "team", "structure": "workspace", "account_user_role": "account-owner"},
						"entitlement":              map[string]any{"renews_at": expiry.Format(time.RFC3339)},
						"last_active_subscription": map[string]any{"will_renew": true},
					},
				}})
				return
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer server.Close()

		acc := makeLegacy(expiry, OpenAISubscriptionCheckStatusOK, 0, true)
		info := &OpenAITokenInfo{AccessToken: "bearer", ChatGPTAccountID: "workspace"}
		syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, acc, "", inWindowNow)
		require.Equal(t, OpenAISubscriptionCheckStatusOK, info.SubscriptionCheckStatus)
		require.Equal(t, OpenAISubscriptionSourceSubscriptions, info.SubscriptionExpiresSource)
		require.Equal(t, inWindowNow.Add(time.Hour).Format(time.RFC3339Nano), info.SubscriptionNextCheckAt)
		acc.Credentials = mergeOpenAIRefreshCredentials(acc.Credentials, info, nil)
		require.False(t, isOpenAISubscriptionCheckDue(acc, inWindowNow.Add(30*time.Minute)))
		require.False(t, isOpenAISubscriptionCheckDue(acc, inWindowNow.Add(59*time.Minute)))
		require.True(t, isOpenAISubscriptionCheckDue(acc, inWindowNow.Add(time.Hour)))
	})

	t.Run("legacy_post_expiry_count_from_inside_3h_window_preserves_first_6h_backoff", func(t *testing.T) {
		renewTrue := true
		legacyChecked := expiry.Add(2*time.Hour + 45*time.Minute)
		acc := makeLegacy(legacyChecked.Add(time.Hour), OpenAISubscriptionCheckStatusOK, 0, true)
		acc.Credentials["subscription_checked_at"] = legacyChecked.Format(time.RFC3339Nano)
		acc.Credentials["subscription_post_expiry_checks"] = 1

		require.False(t, isOpenAISubscriptionCheckDue(acc, legacyChecked.Add(30*time.Minute)))
		checkAt := legacyChecked.Add(time.Hour) // E + 3h45m (>= E+3h)
		require.True(t, isOpenAISubscriptionCheckDue(acc, checkAt))
		info := &OpenAITokenInfo{SubscriptionExpiresAt: expiry.Format(time.RFC3339), SubscriptionWillRenew: &renewTrue}
		delay, step := nextOpenAISubscriptionCheck(info, acc, checkAt, false)
		require.Equal(t, 6*time.Hour, delay)
		require.Equal(t, 1, step)

		// After the 6h post-window check is recorded, the following check advances to 24h.
		info.SubscriptionPostExpiryChecks = step
		setOpenAISubscriptionSuccess(info, checkAt, delay, OpenAISubscriptionCheckStatusOK)
		acc.Credentials = mergeOpenAIRefreshCredentials(acc.Credentials, info, nil)
		nextDelay, nextStep := nextOpenAISubscriptionCheck(&OpenAITokenInfo{SubscriptionExpiresAt: expiry.Format(time.RFC3339), SubscriptionWillRenew: &renewTrue}, acc, checkAt.Add(delay), false)
		require.Equal(t, 24*time.Hour, nextDelay)
		require.Equal(t, 2, nextStep)
	})

	t.Run("failed_or_rate_limited_schedule_is_preserved", func(t *testing.T) {
		for _, status := range []string{OpenAISubscriptionCheckStatusFailed, OpenAISubscriptionCheckStatusRateLimited, OpenAISubscriptionCheckStatusCFBlocked, OpenAISubscriptionCheckStatusDeactivated} {
			acc := makeLegacy(legacyOvershotNext, status, 0, true)
			require.False(t, isOpenAISubscriptionCheckDue(acc, expiry.Add(time.Hour)), "status=%s", status)
		}
		accFailCount := makeLegacy(legacyOvershotNext, OpenAISubscriptionCheckStatusOK, 1, true)
		require.False(t, isOpenAISubscriptionCheckDue(accFailCount, expiry.Add(time.Hour)))
	})

	t.Run("run_once_immediately_refreshes_legacy_overshot_account_and_restores_24h", func(t *testing.T) {
		renewedUntil := "2027-01-13T03:45:20Z"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "accounts/check") {
				_ = json.NewEncoder(w).Encode(map[string]any{"accounts": map[string]any{
					"workspace": map[string]any{
						"account": map[string]any{"account_id": "workspace", "plan_type": "team", "structure": "workspace", "account_user_role": "account-owner"},
					},
				}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"active_until": renewedUntil, "will_renew": true})
		}))
		defer server.Close()

		acc := makeLegacy(legacyOvershotNext, OpenAISubscriptionCheckStatusOK, 0, true)
		repo := &subscriptionRefreshTestRepo{
			t:       t,
			pages:   [][]Account{{*acc}},
			updates: map[int64]map[string]any{},
		}
		svc := NewOpenAISubscriptionRefreshService(repo, nil, func(_, proxyURL string) (*req.Client, error) {
			return newQuotaRedirectingFactory(server)(proxyURL)
		}, nil)
		t.Cleanup(svc.Stop)
		now := time.Date(2026, 12, 13, 6, 10, 0, 0, time.UTC)
		svc.now = func() time.Time { return now }

		require.NoError(t, svc.RunOnce(t.Context()))
		updated := repo.updates[41]
		require.NotNil(t, updated)
		require.Equal(t, renewedUntil, updated["subscription_expires_at"])
		require.Equal(t, now.Add(24*time.Hour).Format(time.RFC3339Nano), updated["subscription_next_check_at"])
	})
}

func TestOpenAISubscriptionJWTPlanDifferenceWithoutWebConfirmation(t *testing.T) {
	const webExpiry = "2026-12-27T00:00:00Z"
	const jwtExpiry = "2026-12-20T00:00:00Z"
	for _, tc := range []struct {
		name, existingUser, incomingUser, source, wantPlan, wantExpiry, wantSource string
	}{
		{"same subject and sourced Web observation", "user", "user", OpenAISubscriptionSourceSubscriptions, "plus", webExpiry, OpenAISubscriptionSourceSubscriptions},
		{"same subject and legacy Web observation", "user", "user", "", "plus", webExpiry, ""},
		{"legacy plan change with unknown old user", "", "user", "", "pro", "", ""},
		{"same subject with only a JWT observation", "user", "user", OpenAISubscriptionSourceIDToken, "pro", "", ""},
		{"different subject", "old-user", "new-user", OpenAISubscriptionSourceSubscriptions, "pro", jwtExpiry, OpenAISubscriptionSourceIDToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
				"chatgpt_account_id": "target", "chatgpt_user_id": tc.existingUser, "plan_type": "plus",
				"subscription_expires_at": webExpiry, "subscription_expires_source": tc.source,
			}}
			info := &OpenAITokenInfo{ChatGPTAccountID: "target", ChatGPTUserID: tc.incomingUser, PlanType: "pro", IDTokenSubscriptionActiveUntil: jwtExpiry}
			syncOpenAISubscriptionChainA2(t.Context(), nil, info, account, "", time.Now())
			merged := &Account{Credentials: mergeOpenAIRefreshCredentials(account.Credentials, info, (&OpenAIOAuthService{}).BuildAccountCredentials(info))}
			require.Equal(t, tc.wantPlan, merged.GetCredential("plan_type"))
			require.Equal(t, tc.wantExpiry, merged.GetCredential("subscription_expires_at"))
			require.Equal(t, tc.wantSource, merged.GetCredential("subscription_expires_source"))
			require.Empty(t, info.SubscriptionCheckedAt)
			require.Equal(t, OpenAISubscriptionCheckStatusFailed, info.SubscriptionCheckStatus)
		})
	}
}

func TestOpenAISubscriptionFreshJWTOfflineFallback(t *testing.T) {
	const expiry = "2026-12-27T12:00:15+00:00"
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"workspace","chatgpt_subscription_active_until":"` + expiry + `"}}`))
	claims, err := openai.ParseIDToken("e30." + payload + ".signature")
	require.NoError(t, err)
	user := claims.GetUserInfo()
	require.Equal(t, expiry, user.SubscriptionActiveUntil)
	require.Equal(t, "workspace", user.ChatGPTAccountID)
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "workspace", "workspace_role": "account-member", "workspace_structure": "workspace",
		"subscription_checked_at": "2026-12-05T00:00:00Z",
	}}
	for _, source := range []string{"", OpenAISubscriptionSourceIDToken, OpenAISubscriptionSourceSubscriptions, OpenAISubscriptionSourceEntitlementRenews, OpenAISubscriptionSourceEntitlementExpires} {
		const older = "2026-12-20T00:00:00Z"
		account.Credentials["subscription_expires_at"] = older
		account.Credentials["subscription_expires_source"] = source
		info := &OpenAITokenInfo{ChatGPTAccountID: user.ChatGPTAccountID, IDTokenSubscriptionActiveUntil: user.SubscriptionActiveUntil}
		syncOpenAISubscriptionChainA2(t.Context(), nil, info, account, "", time.Now())
		merged := mergeOpenAIRefreshCredentials(account.Credentials, info, nil)
		require.Equal(t, OpenAISubscriptionCheckStatusFailed, merged["subscription_check_status"])
		require.Equal(t, "account-member", merged["workspace_role"])
		require.Equal(t, "2026-12-05T00:00:00Z", merged["subscription_checked_at"])
		if source == OpenAISubscriptionSourceIDToken {
			require.Equal(t, expiry, merged["subscription_expires_at"])
		} else {
			require.Equal(t, older, merged["subscription_expires_at"])
		}
	}
	info := &OpenAITokenInfo{IDTokenSubscriptionActiveUntil: expiry}
	syncOpenAISubscriptionChainA2(t.Context(), nil, info, account, "", time.Now())
	require.Empty(t, info.SubscriptionExpiresAt, "a JWT value without its workspace ID cannot be used")
}

func TestOpenAISubscriptionUnauthorizedPreservesMatchingIdentity(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "workspace", "chatgpt_user_id": "previous-member",
		"subscription_expires_at": "2026-12-27T00:00:00Z", "subscription_expires_source": OpenAISubscriptionSourceSubscriptions,
		"subscription_will_renew": false, "workspace_role": "account-owner", "workspace_structure": "workspace",
	}}
	info := &OpenAITokenInfo{AccessToken: "bearer"}
	upstream := syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", time.Now())
	require.Equal(t, chatGPTWebUnauthorized, upstream.Status)
	require.Equal(t, OpenAISubscriptionCheckStatusFailed, info.SubscriptionCheckStatus)
	require.EqualValues(t, 1, calls.Load())
	require.False(t, info.ClearWorkspaceRole)
	require.False(t, info.ClearSubscriptionExpiresAt)

	info = &OpenAITokenInfo{AccessToken: "bearer", ChatGPTAccountID: "workspace", ChatGPTUserID: "new-member"}
	syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", time.Now())
	require.EqualValues(t, 2, calls.Load())
	merged := mergeOpenAIRefreshCredentials(account.Credentials, info, nil)
	for _, key := range []string{"subscription_expires_at", "subscription_expires_source", "subscription_will_renew", "workspace_role", "workspace_structure"} {
		require.NotContains(t, merged, key)
	}
}

type subscriptionManualRefreshRepo struct {
	AccountRepository
	account *Account
}

func (r *subscriptionManualRefreshRepo) GetByID(context.Context, int64) (*Account, error) {
	return r.account, nil
}

func (r *subscriptionManualRefreshRepo) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, _ int64, expected map[string]any, _ *int64, replacement map[string]any) (bool, error) {
	if !reflect.DeepEqual(r.account.Credentials, expected) {
		return false, nil
	}
	r.account.Credentials = replacement
	return true, nil
}

func TestOpenAISubscriptionManualRefreshBypassesCacheWithoutRefreshToken(t *testing.T) {
	now := time.Now().UTC()
	before := now.Add(24 * time.Hour).Format(time.RFC3339)
	after := now.Add(48 * time.Hour).Format(time.RFC3339)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/backend-api/subscriptions" {
			_ = json.NewEncoder(w).Encode(map[string]any{"active_until": after})
			return
		}
		_, _ = w.Write([]byte(`{"accounts":{"workspace":{"account":{"plan_type":"team","structure":"workspace","account_user_role":"account-member"}}}}`))
	}))
	defer server.Close()
	account := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{
		"access_token": "bearer", "chatgpt_account_id": "workspace", "plan_type": "team", "expires_at": before,
		"subscription_expires_at": before, "subscription_next_check_at": now.Add(time.Hour).Format(time.RFC3339),
		"subscription_expires_source": OpenAISubscriptionSourceEntitlementExpires, "subscription_will_renew": false,
		"subscription_checked_at": now.Format(time.RFC3339), "subscription_check_status": OpenAISubscriptionCheckStatusOK,
		"workspace_role": "account-owner", "workspace_structure": "workspace",
	}, Extra: map[string]any{"privacy_mode": PrivacyModeTrainingOff}}
	repo := &subscriptionManualRefreshRepo{account: account}
	svc := &OpenAIOAuthService{accountRepo: repo, privacyClientFactory: newQuotaRedirectingFactory(server)}
	svc.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil))
	cached, err := svc.RefreshAccountToken(t.Context(), account)
	require.NoError(t, err)
	require.Equal(t, before, cached.SubscriptionExpiresAt)
	require.Equal(t, OpenAISubscriptionSourceEntitlementExpires, cached.SubscriptionExpiresSource)
	require.NotNil(t, cached.SubscriptionWillRenew)
	require.False(t, *cached.SubscriptionWillRenew)
	require.Equal(t, "account-owner", cached.WorkspaceRole)
	require.Zero(t, calls.Load())
	updated, err := svc.RefreshAndSaveAccountToken(t.Context(), account)
	require.NoError(t, err)
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, after, updated.GetCredential("subscription_expires_at"))
	require.Equal(t, OpenAISubscriptionSourceSubscriptions, updated.GetCredential("subscription_expires_source"))
	require.Equal(t, "account-member", updated.GetCredential("workspace_role"))
	require.NotContains(t, updated.Credentials, "subscription_will_renew")
	require.Equal(t, "bearer", updated.GetCredential("access_token"))
}

type reusedSubscriptionRefreshRepo struct {
	subscriptionManualRefreshRepo
	write func(int64, *Account, map[string]any, []string) (bool, error)
}

func (r *reusedSubscriptionRefreshRepo) UpdateOpenAISubscriptionState(_ context.Context, id int64, expected *Account, updates map[string]any, deletes []string) (bool, error) {
	return r.write(id, expected, updates, deletes)
}

func TestOpenAISubscriptionManualRefreshChecksReusedToken(t *testing.T) {
	const expiry = "2099-12-06T00:00:00Z"
	for _, tc := range []struct {
		name, status string
		age          time.Duration
		skip, reject bool
	}{
		{name: "old success", status: OpenAISubscriptionCheckStatusOK, age: time.Minute},
		{name: "recent failure", status: OpenAISubscriptionCheckStatusFailed, age: time.Second},
		{name: "recent success", status: OpenAISubscriptionCheckStatusOK, age: time.Second},
		{name: "stale CAS", status: OpenAISubscriptionCheckStatusOK, age: time.Minute, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				asserted := r.Header.Get("Authorization")
				if asserted != "Bearer rotated-access" {
					t.Errorf("used authorization %q", asserted)
				}
				if strings.Contains(r.URL.Path, "accounts/check") {
					_, _ = w.Write([]byte(`{"accounts":{"target":{"account":{"plan_type":"plus"}}}}`))
					return
				}
				_, _ = w.Write([]byte(`{"active_until":"` + expiry + `"}`))
			}))
			defer server.Close()
			proxyID := int64(3)
			before := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
				ProxyID: &proxyID, Proxy: &Proxy{Protocol: "http", Host: "127.0.0.1", Port: 3128}, Credentials: map[string]any{
					"access_token": "old-access", "refresh_token": "old-refresh", "chatgpt_account_id": "target", "chatgpt_user_id": "member",
				}}
			fresh := snapshotOAuthRefreshAccount(before)
			fresh.Credentials["access_token"], fresh.Credentials["refresh_token"] = "rotated-access", "rotated-refresh"
			fresh.Credentials["subscription_checked_at"] = time.Now().Add(-tc.age).UTC().Format(time.RFC3339Nano)
			fresh.Credentials["subscription_check_status"] = tc.status
			writes := 0
			repo := &reusedSubscriptionRefreshRepo{subscriptionManualRefreshRepo: subscriptionManualRefreshRepo{account: fresh}}
			repo.write = func(id int64, expected *Account, updates map[string]any, deletes []string) (bool, error) {
				writes++
				require.Equal(t, fresh.ID, id)
				require.Same(t, fresh, expected)
				require.Equal(t, expiry, updates["subscription_expires_at"])
				require.Equal(t, OpenAISubscriptionCheckStatusOK, updates["subscription_check_status"])
				for key := range updates {
					require.True(t, IsOpenAISubscriptionCredentialKey(key), key)
				}
				for _, key := range deletes {
					require.True(t, IsOpenAISubscriptionCredentialKey(key), key)
				}
				return !tc.reject, nil
			}
			svc := &OpenAIOAuthService{accountRepo: repo}
			svc.SetRefreshAPI(NewOAuthRefreshAPI(repo, nil))
			svc.SetScopedPrivacyClientFactory(func(scope, proxyURL string) (*req.Client, error) {
				require.Equal(t, "acct:42", scope)
				require.Equal(t, "http://127.0.0.1:3128", proxyURL)
				return newQuotaRedirectingFactory(server)(proxyURL)
			})
			updated, err := svc.RefreshAndSaveAccountToken(t.Context(), before)
			require.NoError(t, err)
			require.Equal(t, "rotated-access", updated.GetCredential("access_token"))
			require.Equal(t, "rotated-refresh", updated.GetCredential("refresh_token"))
			if tc.skip {
				require.Zero(t, calls.Load())
				require.Zero(t, writes)
			} else {
				require.EqualValues(t, 2, calls.Load())
				require.Equal(t, 1, writes)
			}
			if tc.skip || tc.reject {
				require.Empty(t, updated.GetCredential("subscription_expires_at"))
			} else {
				require.Equal(t, expiry, updated.GetCredential("subscription_expires_at"))
				require.Empty(t, fresh.GetCredential("subscription_expires_at"))
			}
		})
	}
}

type subscriptionRefreshTestRepo struct {
	t       *testing.T
	pages   [][]Account
	updates map[int64]map[string]any
	calls   []int
}

func (r *subscriptionRefreshTestRepo) ListWithFilters(_ context.Context, params pagination.PaginationParams, platform, kind, status, _ string, _ int64, _ string) ([]Account, *pagination.PaginationResult, error) {
	require.Equal(r.t, PlatformOpenAI, platform)
	require.Equal(r.t, AccountTypeOAuth, kind)
	require.Equal(r.t, "", status)
	require.Equal(r.t, "id", params.SortBy)
	r.calls = append(r.calls, params.Page)
	return r.pages[params.Page-1], &pagination.PaginationResult{Pages: len(r.pages)}, nil
}

func (r *subscriptionRefreshTestRepo) UpdateOpenAISubscriptionState(_ context.Context, id int64, expected *Account, updates map[string]any, deletes []string) (bool, error) {
	require.Equal(r.t, id, expected.ID)
	if id == 9 {
		return false, errors.New("isolated write failure")
	}
	credentials := maps.Clone(expected.Credentials)
	for _, key := range deletes {
		require.True(r.t, IsOpenAISubscriptionCredentialKey(key))
		delete(credentials, key)
	}
	for key, value := range updates {
		require.True(r.t, IsOpenAISubscriptionCredentialKey(key))
		credentials[key] = value
	}
	r.updates[id] = credentials
	return true, nil
}

func TestOpenAISubscriptionRefreshRunOnce(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	const oldExpiry = "2026-12-09T00:00:00Z"
	var cfCalls, scaledCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accountID := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer token-")
		w.Header().Set("Content-Type", "application/json")
		switch accountID {
		case "1":
			cfCalls.Add(1)
			w.Header().Set("cf-mitigated", "challenge")
			w.WriteHeader(http.StatusServiceUnavailable)
		case "3":
			scaledCalls.Add(1)
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusTooManyRequests)
		case "9", "10":
			_, _ = w.Write([]byte(`{"accounts":{"workspace":{"account":{"plan_type":"free","structure":"personal"}}}}`))
		default:
			t.Errorf("unexpected subscription request for account %s", accountID)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	account := func(id int64, proxy *int64) Account {
		a := Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, ProxyID: proxy, Credentials: map[string]any{
			"access_token": "token-" + strconv.FormatInt(id, 10), "refresh_token": "preserved", "chatgpt_account_id": "workspace",
			"expires_at": now.Add(time.Hour).Format(time.RFC3339), "subscription_expires_at": oldExpiry, "workspace_role": "owner",
		}}
		if proxy != nil {
			a.Proxy = &Proxy{Protocol: "http", Host: "127.0.0.1", Port: 3128}
		}
		return a
	}
	proxyA, proxyB, proxyC := int64(1), int64(2), int64(3)
	page := make([]Account, openAISubscriptionRefreshPageSize)
	page[0], page[1] = account(1, nil), account(2, nil)
	page[2], page[3] = account(3, &proxyA), account(4, &proxyA)
	page[4] = account(5, &proxyB)
	page[4].Credentials["subscription_next_check_at"] = now.Add(time.Hour).Format(time.RFC3339)
	page[5] = account(6, &proxyB)
	page[5].ParentAccountID = &proxyA
	page[6] = account(7, &proxyB)
	page[6].Credentials[openAIAuthModeCredentialKey] = OpenAIAuthModePersonalAccessToken
	page[7] = account(8, &proxyB)
	page[7].Credentials["expires_at"] = now.Format(time.RFC3339)
	page[8] = account(9, &proxyB)
	second := account(10, &proxyB)
	second.Credentials["plan_type"] = "plus"
	second.Credentials["subscription_next_check_at"] = now.Format(time.RFC3339)
	brokenProxy := account(11, &proxyC)
	brokenProxy.Proxy = nil
	repo := &subscriptionRefreshTestRepo{t: t, pages: [][]Account{page, {second, brokenProxy}}, updates: make(map[int64]map[string]any)}
	locks := &fakeLeaderLockCache{}
	var scopes []string
	svc := NewOpenAISubscriptionRefreshService(repo, nil, func(scope, proxyURL string) (*req.Client, error) {
		scopes = append(scopes, scope)
		if scope != "acct:1" {
			require.Contains(t, proxyURL, "127.0.0.1:3128")
		}
		return newQuotaRedirectingFactory(server)(proxyURL)
	}, locks)
	t.Cleanup(svc.Stop)
	svc.now = func() time.Time { return now }
	require.NoError(t, svc.RunOnce(t.Context()))
	require.Equal(t, []int{1, 2}, repo.calls)
	require.Equal(t, []string{"acct:1", "acct:3", "acct:9", "acct:10"}, scopes)
	require.EqualValues(t, 1, cfCalls.Load())
	require.EqualValues(t, 1, scaledCalls.Load())
	require.Len(t, repo.updates, 4)
	require.Equal(t, OpenAISubscriptionCheckStatusCFBlocked, repo.updates[1]["subscription_check_status"])
	require.Equal(t, OpenAISubscriptionCheckStatusRateLimited, repo.updates[3]["subscription_check_status"])
	require.Equal(t, OpenAISubscriptionCheckStatusOK, repo.updates[10]["subscription_check_status"])
	require.Equal(t, OpenAISubscriptionCheckStatusFailed, repo.updates[11]["subscription_check_status"])
	require.Equal(t, now.Add(time.Hour).Format(time.RFC3339), repo.updates[1]["subscription_next_check_at"])
	require.Equal(t, now.Add(2*time.Hour).Format(time.RFC3339), repo.updates[3]["subscription_next_check_at"])
	require.Equal(t, oldExpiry, repo.updates[1]["subscription_expires_at"])
	require.Equal(t, "owner", repo.updates[3]["workspace_role"])
	require.Equal(t, "token-10", repo.updates[10]["access_token"])
	require.Equal(t, "preserved", repo.updates[10]["refresh_token"])
	require.Equal(t, "free", repo.updates[10]["plan_type"])
	require.NotContains(t, repo.updates[10], "subscription_expires_at")
	require.NotContains(t, repo.updates[10], "workspace_role")
	acquired, err := locks.TryAcquireLeaderLock(t.Context(), openAISubscriptionRefreshLeaderKey, "peer", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, svc.RunOnce(t.Context()))
	require.Equal(t, []int{1, 2}, repo.calls, "a peer holding the lease must prevent scanning")
}

func TestOpenAISubscriptionRefreshCooldownSurvivesSweepAndHonorsRetryAfter(t *testing.T) {
	start := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	now := start
	var billingCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "accounts/check") {
			_, _ = w.Write([]byte(`{"accounts":{"target":{"account":{"structure":"personal"},"entitlement":{"expires_at":"2026-12-08T00:00:00Z"}}}}`))
			return
		}
		if billingCalls.Add(1) == 1 {
			w.Header().Set("Retry-After", "108000")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"plan_type":"plus"}`))
	}))
	defer server.Close()
	accounts := []Account{
		{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{
			"access_token": "bearer-one", "chatgpt_account_id": "target", "plan_type": "plus",
		}},
		{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{
			"access_token": "bearer-two", "chatgpt_account_id": "target", "plan_type": "free",
		}},
	}
	repo := &subscriptionRefreshTestRepo{t: t, pages: [][]Account{accounts}, updates: make(map[int64]map[string]any)}
	svc := NewOpenAISubscriptionRefreshService(repo, nil, func(_, proxyURL string) (*req.Client, error) {
		return newQuotaRedirectingFactory(server)(proxyURL)
	}, nil)
	t.Cleanup(svc.Stop)
	svc.now = func() time.Time { return now }
	require.NoError(t, svc.RunOnce(t.Context()))
	require.EqualValues(t, 1, billingCalls.Load())
	require.Equal(t, OpenAISubscriptionCheckStatusOK, repo.updates[1]["subscription_check_status"])
	require.Equal(t, start.Add(30*time.Hour).Format(time.RFC3339), repo.updates[1]["subscription_next_check_at"])
	require.NotContains(t, repo.updates, int64(2))
	accounts[0].Credentials = repo.updates[1]
	now = start.Add(29 * time.Hour)
	require.NoError(t, svc.RunOnce(t.Context()))
	require.EqualValues(t, 1, billingCalls.Load())
	require.NotContains(t, repo.updates, int64(2))
	now = start.Add(30 * time.Hour)
	require.NoError(t, svc.RunOnce(t.Context()))
	require.EqualValues(t, 3, billingCalls.Load())
	require.Equal(t, "plus", repo.updates[2]["plan_type"])
}

type subscriptionBlockingRepo struct {
	OpenAISubscriptionRefreshRepository
	started chan struct{}
}

func (r *subscriptionBlockingRepo) ListWithFilters(ctx context.Context, _ pagination.PaginationParams, _, _, _, _ string, _ int64, _ string) ([]Account, *pagination.PaginationResult, error) {
	close(r.started)
	<-ctx.Done()
	return nil, nil, ctx.Err()
}

func TestOpenAISubscriptionRefreshStopCancelsActiveSweep(t *testing.T) {
	repo := &subscriptionBlockingRepo{started: make(chan struct{})}
	locks := &fakeLeaderLockCache{}
	svc := NewOpenAISubscriptionRefreshService(repo, nil, nil, locks)
	svc.Start()
	svc.Start()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- svc.RunOnce(ctx) }()
	select {
	case <-repo.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	svc.Stop()
	svc.Stop()
	require.ErrorIs(t, <-done, context.Canceled)
	require.ErrorIs(t, svc.RunOnce(t.Context()), context.Canceled)
	acquired, err := locks.TryAcquireLeaderLock(t.Context(), openAISubscriptionRefreshLeaderKey, "peer", time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
}

func TestOpenAISubscriptionDoesNotDowngradeHigherAccuracySource(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	const (
		renewsAt  = "2026-12-30T18:13:12+00:00"
		expiresAt = "2026-12-31T00:13:12+00:00"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "accounts/check") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": map[string]any{
					"ws-1": map[string]any{
						"account":                  map[string]any{"account_id": "ws-1", "plan_type": "team", "structure": "workspace", "account_user_role": "account-owner"},
						"entitlement":              map[string]any{"renews_at": renewsAt, "expires_at": expiresAt},
						"last_active_subscription": map[string]any{"will_renew": true},
					},
				},
			})
			return
		}
		// /subscriptions omits top-level active_until and only has entitlement.expires_at (+6h buffer)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type":   "team",
			"will_renew":  false,
			"entitlement": map[string]any{"expires_at": expiresAt},
		})
	}))
	defer server.Close()

	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "ws-1"}}
	info := &OpenAITokenInfo{AccessToken: "bearer"}
	syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", now)
	require.Equal(t, renewsAt, info.SubscriptionExpiresAt)
	require.Equal(t, OpenAISubscriptionSourceEntitlementRenews, info.SubscriptionExpiresSource)
	require.NotNil(t, info.SubscriptionWillRenew)
	require.False(t, *info.SubscriptionWillRenew)
}

func TestOpenAISubscriptionDoesNotDowngradeStoredHigherAccuracyAcrossRounds(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	const (
		storedActiveUntil = "2026-12-30T18:13:12+00:00"
		bufferedExpiresAt = "2026-12-31T00:13:12+00:00"
		previousCheckedAt = "2026-12-05T00:00:00Z"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "accounts/check") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": map[string]any{
					"ws-1": map[string]any{
						"account":                  map[string]any{"account_id": "ws-1", "plan_type": "team", "structure": "workspace", "account_user_role": "account-member"},
						"entitlement":              map[string]any{"expires_at": bufferedExpiresAt},
						"last_active_subscription": map[string]any{"will_renew": false},
					},
				},
			})
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id":          "ws-1",
		"plan_type":                   "team",
		"subscription_expires_at":     storedActiveUntil,
		"subscription_expires_source": OpenAISubscriptionSourceSubscriptions,
		"subscription_will_renew":     true,
		"subscription_checked_at":     previousCheckedAt,
		"workspace_role":              "account-owner",
		"workspace_structure":         "workspace",
	}}
	info := &OpenAITokenInfo{AccessToken: "bearer"}
	syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", now)
	merged := mergeOpenAIRefreshCredentials(account.Credentials, info, nil)
	require.Equal(t, storedActiveUntil, merged["subscription_expires_at"])
	require.Equal(t, OpenAISubscriptionSourceSubscriptions, merged["subscription_expires_source"])
	require.Equal(t, previousCheckedAt, merged["subscription_checked_at"])
	require.Equal(t, OpenAISubscriptionCheckStatusFailed, merged["subscription_check_status"])
	require.Equal(t, 1, merged["subscription_fail_count"])
	require.Equal(t, "account-member", merged["workspace_role"])
	require.Equal(t, false, merged["subscription_will_renew"])
}

func TestOpenAISubscriptionSubjectChangeClearsPriorCheckedAtAndRebaseDoesNotCarryOldSub(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	account := &Account{ID: 88, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Credentials: map[string]any{
		"access_token":                "old-at",
		"refresh_token":               "old-rt",
		"chatgpt_account_id":          "ws-old",
		"chatgpt_user_id":             "user-old",
		"plan_type":                   "team",
		"subscription_expires_at":     "2026-12-30T18:13:12+00:00",
		"subscription_expires_source": OpenAISubscriptionSourceSubscriptions,
		"subscription_checked_at":     "2026-12-05T00:00:00Z",
		"subscription_next_check_at":  "2026-12-06T00:00:00Z",
		"workspace_role":              "account-owner",
		"workspace_structure":         "workspace",
	}}
	info := &OpenAITokenInfo{
		AccessToken:      "new-at",
		RefreshToken:     "new-rt",
		ChatGPTAccountID: "ws-new",
		ChatGPTUserID:    "user-new",
	}
	syncOpenAISubscriptionChainA2(t.Context(), nil, info, account, "", now)
	merged := mergeOpenAIRefreshCredentials(account.Credentials, info, (&OpenAIOAuthService{}).BuildAccountCredentials(info))
	require.NotContains(t, merged, "subscription_checked_at")
	require.NotContains(t, merged, "subscription_expires_at")
	require.NotContains(t, merged, "workspace_role")
	require.NotContains(t, merged, "plan_type")
	require.Equal(t, OpenAISubscriptionCheckStatusFailed, merged["subscription_check_status"])

	// Simulate proxy change + concurrent background scanner update on old subject during CAS rebase.
	proxyNew := int64(99)
	current := snapshotOAuthRefreshAccount(account)
	current.ProxyID = &proxyNew
	current.Credentials["subscription_next_check_at"] = "2026-12-07T00:00:00Z"
	current.Credentials["subscription_expires_at"] = "2026-12-31T18:13:12+00:00"
	current.Credentials["workspace_role"] = "account-owner"
	var persisted map[string]any
	repo := &subjectChangeRebaseRepo{
		current: current,
		onWrite: func(expectedCreds map[string]any, expectedProxy *int64, next map[string]any) (bool, error) {
			if expectedProxy == nil || *expectedProxy != proxyNew {
				return false, nil
			}
			persisted = maps.Clone(next)
			return true, nil
		},
	}
	_, applied, err := persistOpenAIRefreshCredentials(t.Context(), repo, account, merged)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, "ws-new", persisted["chatgpt_account_id"])
	require.NotContains(t, persisted, "subscription_expires_at")
	require.NotContains(t, persisted, "subscription_checked_at")
	require.NotContains(t, persisted, "workspace_role")
	require.NotContains(t, persisted, "plan_type")
	require.Equal(t, OpenAISubscriptionCheckStatusFailed, persisted["subscription_check_status"])
}

type subjectChangeRebaseRepo struct {
	subscriptionManualRefreshRepo
	current *Account
	onWrite func(expectedCreds map[string]any, expectedProxy *int64, next map[string]any) (bool, error)
}

func (r *subjectChangeRebaseRepo) GetByID(_ context.Context, _ int64) (*Account, error) {
	return snapshotOAuthRefreshAccount(r.current), nil
}

func (r *subjectChangeRebaseRepo) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, _ int64, expectedCredentials map[string]any, expectedProxyID *int64, credentials map[string]any) (bool, error) {
	return r.onWrite(expectedCredentials, expectedProxyID, credentials)
}

func TestOpenAISubscriptionRefreshRecordsFailureForExpiredAccessTokenOnlyAccount(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	const oldExpiry = "2026-12-09T00:00:00Z"
	const oldChecked = "2026-12-05T00:00:00Z"
	var upstreamCalls atomic.Int32
	account := Account{
		ID: 55, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
		Credentials: map[string]any{
			"access_token":                "expired-only-token",
			"expires_at":                  now.Add(-time.Minute).Format(time.RFC3339),
			"chatgpt_account_id":          "ws-1",
			"subscription_expires_at":     oldExpiry,
			"subscription_expires_source": OpenAISubscriptionSourceSubscriptions,
			"subscription_checked_at":     oldChecked,
			"subscription_next_check_at":  now.Add(-time.Minute).Format(time.RFC3339),
		},
	}
	repo := &subscriptionRefreshTestRepo{t: t, pages: [][]Account{{account}}, updates: make(map[int64]map[string]any)}
	svc := NewOpenAISubscriptionRefreshService(repo, nil, func(_, _ string) (*req.Client, error) {
		upstreamCalls.Add(1)
		return nil, errors.New("should not call upstream for expired access-token-only account")
	}, nil)
	t.Cleanup(svc.Stop)
	svc.now = func() time.Time { return now }

	require.NoError(t, svc.RunOnce(t.Context()))
	require.Zero(t, upstreamCalls.Load())
	require.Contains(t, repo.updates, int64(55))
	require.Equal(t, oldExpiry, repo.updates[55]["subscription_expires_at"])
	require.Equal(t, oldChecked, repo.updates[55]["subscription_checked_at"])
	require.Equal(t, OpenAISubscriptionCheckStatusFailed, repo.updates[55]["subscription_check_status"])
	require.Equal(t, 1, repo.updates[55]["subscription_fail_count"])
	require.Equal(t, now.Add(time.Hour).Format(time.RFC3339), repo.updates[55]["subscription_next_check_at"])
}

func TestOpenAISubscriptionExplicitDeactivationOnlyInChainA2(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	const activeUntil = "2026-12-30T18:13:12+00:00"
	var subCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "accounts/check") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": map[string]any{
					"ws-1": map[string]any{
						"account": map[string]any{
							"account_id":        "ws-1",
							"plan_type":         "team",
							"structure":         "workspace",
							"account_user_role": "account-owner",
							"is_deactivated":    false,
							"state":             "suspended",
							"status":            "inactive",
						},
					},
				},
			})
			return
		}
		subCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"active_until": activeUntil, "will_renew": false})
	}))
	defer server.Close()

	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "ws-1"}}
	info := &OpenAITokenInfo{AccessToken: "bearer"}
	syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", now)
	require.EqualValues(t, 1, subCalls.Load())
	require.Equal(t, OpenAISubscriptionCheckStatusOK, info.SubscriptionCheckStatus)
	require.Equal(t, activeUntil, info.SubscriptionExpiresAt)
	require.Equal(t, "account-owner", info.WorkspaceRole)
}

func TestOpenAISubscriptionSubjectChangeEarlyDeactivatedClearsOldPlan(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		accounts string
		subCode  int
	}{
		{"explicit is_deactivated", `{"accounts":{"ws-new":{"account":{"account_id":"ws-new","is_deactivated":true}}}}`, 0},
		{"missing target and 404", `{"accounts":{"other":{"account":{"account_id":"other"}}}}`, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(r.URL.Path, "accounts/check") {
					_, _ = w.Write([]byte(tc.accounts))
					return
				}
				w.WriteHeader(tc.subCode)
			}))
			defer server.Close()
			account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
				"chatgpt_account_id": "ws-old", "plan_type": "team", "workspace_role": "account-owner", "subscription_expires_at": "2026-12-30T00:00:00Z",
			}}
			info := &OpenAITokenInfo{AccessToken: "bearer", ChatGPTAccountID: "ws-new"}
			syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", now)
			merged := mergeOpenAIRefreshCredentials(account.Credentials, info, (&OpenAIOAuthService{}).BuildAccountCredentials(info))
			require.Equal(t, OpenAISubscriptionCheckStatusDeactivated, merged["subscription_check_status"])
			require.NotContains(t, merged, "plan_type")
			require.NotContains(t, merged, "subscription_expires_at")
			require.NotContains(t, merged, "workspace_role")
		})
	}
}

func TestOpenAISubscription503RetryAfterSkipsSecondHopAndUsesReceivedClock(t *testing.T) {
	start := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	current := start
	var subCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "accounts/check") {
			// Simulate 10s request latency before response arrives.
			current = start.Add(10 * time.Second)
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		subCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "ws-1"}}
	info := &OpenAITokenInfo{AccessToken: "bearer"}
	upstream := syncOpenAISubscriptionChainA2WithClock(t.Context(), newQuotaRedirectingFactory(server), info, account, "", func() time.Time { return current })
	require.Zero(t, subCalls.Load(), "503 with Retry-After on accounts/check must skip /subscriptions")
	expectedRetryAt := start.Add(10*time.Second + 7200*time.Second)
	require.Equal(t, expectedRetryAt, upstream.RetryAt)
	require.Equal(t, expectedRetryAt.Format(time.RFC3339), info.SubscriptionNextCheckAt)
}

func TestMergeOpenAIReauthCredentialsPreservesHigherAccuracySameSubjectObservation(t *testing.T) {
	oldCreds := map[string]any{
		"access_token":                "old-at",
		"chatgpt_account_id":          "ws-1",
		"chatgpt_user_id":             "user-1",
		"plan_type":                   "team",
		"subscription_expires_at":     "2026-12-30T18:13:12+00:00",
		"subscription_expires_source": OpenAISubscriptionSourceSubscriptions,
		"subscription_checked_at":     "2026-12-05T00:00:00Z",
		"workspace_role":              "account-owner",
		"workspace_structure":         "workspace",
	}
	// Case 1: both Web endpoints failed on reauth and fell back to id_token_active_until
	failedNew := map[string]any{
		"access_token":                "new-at",
		"chatgpt_account_id":          "ws-1",
		"chatgpt_user_id":             "user-1",
		"plan_type":                   "team",
		"subscription_expires_at":     "2026-12-20T00:00:00Z",
		"subscription_expires_source": OpenAISubscriptionSourceIDToken,
		"subscription_check_status":   OpenAISubscriptionCheckStatusFailed,
		"subscription_fail_count":     1,
		"subscription_next_check_at":  "2026-12-06T01:00:00Z",
	}
	mergedFailed := MergeOpenAIReauthCredentials(oldCreds, failedNew)
	require.Equal(t, "2026-12-30T18:13:12+00:00", mergedFailed["subscription_expires_at"])
	require.Equal(t, OpenAISubscriptionSourceSubscriptions, mergedFailed["subscription_expires_source"])
	require.Equal(t, "2026-12-05T00:00:00Z", mergedFailed["subscription_checked_at"])
	require.Equal(t, OpenAISubscriptionCheckStatusFailed, mergedFailed["subscription_check_status"])

	// Case 2: /subscriptions failed and accounts/check returned +6h entitlement_expires_at + new role/will_renew
	bufferedNew := map[string]any{
		"access_token":                "new-at",
		"chatgpt_account_id":          "ws-1",
		"chatgpt_user_id":             "user-1",
		"plan_type":                   "team",
		"subscription_expires_at":     "2026-12-31T00:13:12+00:00",
		"subscription_expires_source": OpenAISubscriptionSourceEntitlementExpires,
		"subscription_will_renew":     false,
		"subscription_checked_at":     "2026-12-06T00:00:00Z",
		"subscription_check_status":   OpenAISubscriptionCheckStatusOK,
		"workspace_role":              "account-member",
		"workspace_structure":         "workspace",
	}
	mergedBuffered := MergeOpenAIReauthCredentials(oldCreds, bufferedNew)
	require.Equal(t, "2026-12-30T18:13:12+00:00", mergedBuffered["subscription_expires_at"])
	require.Equal(t, OpenAISubscriptionSourceSubscriptions, mergedBuffered["subscription_expires_source"])
	require.Equal(t, "2026-12-05T00:00:00Z", mergedBuffered["subscription_checked_at"])
	require.Equal(t, "account-member", mergedBuffered["workspace_role"])
	require.Equal(t, false, mergedBuffered["subscription_will_renew"])
}

func TestOpenAISubscriptionJWTPlanMismatchRespectsFailureBackoffOnNormalRefresh(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id":          "ws-1",
		"chatgpt_user_id":             "user-1",
		"plan_type":                   "team",
		"subscription_expires_at":     "2026-12-30T18:13:12+00:00",
		"subscription_expires_source": OpenAISubscriptionSourceSubscriptions,
		"subscription_check_status":   OpenAISubscriptionCheckStatusRateLimited,
		"subscription_fail_count":     1,
		"subscription_next_check_at":  now.Add(2 * time.Hour).Format(time.RFC3339),
	}}
	tokenInfo := &OpenAITokenInfo{ChatGPTAccountID: "ws-1", ChatGPTUserID: "user-1", PlanType: "plus"}
	require.True(t, hasValidUnexpiredOpenAISubscriptionMetadata(t.Context(), tokenInfo, account, now))
	require.False(t, hasValidUnexpiredOpenAISubscriptionMetadata(WithForceOpenAISubscriptionSync(t.Context()), tokenInfo, account, now))
}

func TestOpenAISubscriptionMissingTargetPaidBillingKeepsWorkspaceRole(t *testing.T) {
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	const activeUntil = "2026-12-30T18:13:12+00:00"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "accounts/check") {
			_, _ = w.Write([]byte(`{"accounts":{"other":{"account":{"account_id":"other"}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"plan_type":"team","active_until":"` + activeUntil + `","will_renew":true}`))
	}))
	defer server.Close()

	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id":  "ws-1",
		"workspace_role":      "account-owner",
		"workspace_structure": "workspace",
	}}
	info := &OpenAITokenInfo{AccessToken: "bearer"}
	syncOpenAISubscriptionChainA2(t.Context(), newQuotaRedirectingFactory(server), info, account, "", now)
	merged := mergeOpenAIRefreshCredentials(account.Credentials, info, nil)
	require.Equal(t, OpenAISubscriptionCheckStatusOK, merged["subscription_check_status"])
	require.Equal(t, activeUntil, merged["subscription_expires_at"])
	require.Equal(t, "account-owner", merged["workspace_role"])
	require.Equal(t, "workspace", merged["workspace_structure"])
}
