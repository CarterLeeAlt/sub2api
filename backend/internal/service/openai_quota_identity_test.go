package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func setWHAMTestIdentity(account *Account) {
	if account.Credentials == nil {
		account.Credentials = map[string]any{}
	}
	account.Credentials["chatgpt_account_id"] = "workspace-a"
	account.Credentials["chatgpt_user_id"] = "member-a"
	account.Extra[weeklyQuotaIdentityKey] = weeklyQuotaIdentity(account, "workspace-a")
	account.Extra["codex_wham_workspace_matched"] = true
	account.Extra["codex_wham_member_matched"] = true
}

type whamIdentityQueryRepo struct {
	AccountRepository
	mu      sync.Mutex
	account *Account
}

func (r *whamIdentityQueryRepo) GetByID(context.Context, int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return snapshotOAuthRefreshAccount(r.account), nil
}

func TestWHAMQueryCarriesRequestIdentityAndRejectsMismatchedResponse(t *testing.T) {
	for _, response := range []struct{ workspace, member string }{
		{"workspace-a", "member-a"}, {"workspace-a", "member-b"}, {"workspace-b", "member-a"}, {"workspace-a", ""},
	} {
		t.Run(response.workspace+"/"+response.member, func(t *testing.T) {
			account := whamIdentityTestAccount(time.Now().UTC())
			repo := &whamIdentityQueryRepo{account: account}
			tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "token-a"}}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "Bearer token-a", r.Header.Get("Authorization"))
				repo.mu.Lock()
				repo.account.Credentials["access_token"] = "token-b"
				repo.account.Credentials["chatgpt_user_id"] = "member-b"
				repo.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"account_id": response.workspace, "user_id": response.member, "rate_limit": map[string]any{"allowed": true}})
			}))
			defer srv.Close()
			svc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokenCache, nil), newQuotaRedirectingFactory(srv), nil)
			usage, err := svc.QueryUsageWindows(t.Context(), account.ID)
			if response.member == "member-b" || response.workspace != "workspace-a" {
				require.ErrorContains(t, err, "OPENAI_QUOTA_IDENTITY_MISMATCH")
				require.Nil(t, usage)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "member-a", usage.queryIdentity.GetChatGPTUserID())
			require.Equal(t, "token-a", usage.queryIdentity.GetCredential("access_token"))
			for _, spark := range []bool{false, true} {
				updates := buildCodexWhamWindowExtraUpdates(usage, usage.windowsObservedAt, spark)
				require.Equal(t, weeklyQuotaIdentity(usage.queryIdentity, "workspace-a"), updates[weeklyQuotaIdentityKey])
				if response.member == "" {
					require.Nil(t, usage.memberMatched)
				} else {
					require.True(t, quotaIdentityConfirmed(quotaMatchObservation(updates["codex_wham_member_matched"])))
				}
			}
		})
	}
}

func whamIdentityTestAccount(now time.Time) *Account {
	until := now.Add(time.Hour)
	account := &Account{ID: 71, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials:            map[string]any{"access_token": "token-a", "chatgpt_account_id": "workspace-a", "chatgpt_user_id": "member-a"},
		TempUnschedulableUntil: &until,
		TempUnschedulableReason: BuildDetailedAccountSchedulingThresholdReason(AccountSchedulingThresholdReasonInput{
			Platform: PlatformOpenAI, Window: "7d", ThresholdPercent: 80, UsedPercent: 95, Until: until, Now: now.Add(-time.Minute),
		}),
		Extra: map[string]any{
			codexWhamUsageUpdatedAtKey:  formatCodexWhamSnapshotGeneration(now),
			codexWham5hWindowPresentKey: false, codexWham7dWindowPresentKey: true,
			codexWham7dUsedPercentKey: 10.0, "codex_wham_7d_reset_at": until.Format(time.RFC3339),
			"codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
		},
	}
	account.Extra[weeklyQuotaIdentityKey] = weeklyQuotaIdentity(account, "workspace-a")
	return account
}

func TestWHAMIdentityRejectsStaleMemberEvidence(t *testing.T) {
	for _, change := range []struct {
		name   string
		mutate func(*Account)
	}{
		{"same workspace new member", func(a *Account) { a.Credentials["chatgpt_user_id"] = "member-b" }},
		{"new workspace", func(a *Account) { a.Credentials["chatgpt_account_id"] = "workspace-b" }},
		{"new FedRAMP realm", func(a *Account) { a.Credentials["chatgpt_account_is_fedramp"] = true }},
		{"missing identity", func(a *Account) { delete(a.Extra, weeklyQuotaIdentityKey) }},
		{"upstream member mismatch", func(a *Account) { a.Extra["codex_wham_member_matched"] = false }},
		{"upstream workspace mismatch", func(a *Account) { a.Extra["codex_wham_workspace_matched"] = false }},
		{"upstream member unknown", func(a *Account) { a.Extra["codex_wham_member_matched"] = nil }},
		{"upstream workspace unknown", func(a *Account) { a.Extra["codex_wham_workspace_matched"] = nil }},
		{"current member unknown", func(a *Account) { delete(a.Credentials, "chatgpt_user_id") }},
	} {
		t.Run(change.name, func(t *testing.T) {
			now := time.Now().UTC()
			account := whamIdentityTestAccount(now)
			svc := &RateLimitService{}
			state := &OpenAICodexRateLimitState{Window: "7d"}
			require.True(t, openAICodexSnapshotIdentityTrusted(account))
			require.True(t, svc.openAICodexQuota429Recovered(t.Context(), account, state, now))
			require.True(t, shouldClearOpenAISchedulingThresholdPause(account, now, nil))
			change.mutate(account)
			require.False(t, openAICodexSnapshotIdentityTrusted(account), "old match booleans do not identify the current credential owner")
			require.False(t, svc.openAICodexQuota429Recovered(t.Context(), account, state, now))
			require.False(t, shouldClearOpenAISchedulingThresholdPause(account, now, nil))
		})
	}
}
