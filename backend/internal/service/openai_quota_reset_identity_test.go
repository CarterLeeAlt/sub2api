package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type quotaResetIdentityRepo struct {
	whamIdentityQueryRepo
	recoveries     int
	whamRejected   bool
	creditWrites   int
	creditIdentity *Account
	rejectCredits  bool
}

func (r *quotaResetIdentityRepo) RecoverOpenAIQuotaResetIfUnchanged(_ context.Context, expected *Account) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !reflect.DeepEqual(OAuthCredentialIdentity(expected.Credentials), OAuthCredentialIdentity(r.account.Credentials)) {
		return false, nil
	}
	r.recoveries++
	return true, nil
}

func (r *quotaResetIdentityRepo) UpdateOpenAICodexWhamSnapshotIfNewer(_ context.Context, _ int64, expected *Account, _ string, _ map[string]any) (bool, error) {
	r.whamRejected = !reflect.DeepEqual(OAuthCredentialIdentity(expected.Credentials), OAuthCredentialIdentity(r.account.Credentials))
	return !r.whamRejected, nil
}

func (r *quotaResetIdentityRepo) UpdateOpenAIResetCreditSnapshotIfNewer(_ context.Context, _ int64, identity *Account, _ string, _ *OpenAIResetCreditSnapshot) (bool, error) {
	r.creditWrites++
	r.creditIdentity = identity
	return !r.rejectCredits, nil
}

type unavailableResetQuota struct{}

func (unavailableResetQuota) QueryUsage(context.Context, int64) (*OpenAIQuotaUsage, error) {
	return nil, errors.New("quota unavailable")
}
func (unavailableResetQuota) CachePostResetSnapshot(context.Context, int64, *OpenAIQuotaUsage) error {
	return errors.New("unexpected cache write")
}

// Exercise the public reset call too: its idempotency JSON round trip must keep
// the live request identity internally without serializing any credentials.
func TestOpenAIQuotaResetLateResultPreservesNewIdentity(t *testing.T) {
	for _, change := range []string{"member", "workspace", "fedramp", "current"} {
		t.Run(change, func(t *testing.T) {
			original := whamIdentityTestAccount(time.Now().UTC())
			repo := &quotaResetIdentityRepo{whamIdentityQueryRepo: whamIdentityQueryRepo{account: original}}
			tokens := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(original): "token-a"}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer token-a", r.Header.Get("Authorization"))
				if r.Method == http.MethodGet && r.URL.Path == manualResetCreditsPath {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"credits":[{"id":"identity-credit","expires_at":"2026-12-10T00:00:00Z"}]}`))
					return
				}
				if !assert.Equal(t, http.MethodPost, r.Method) || !assert.Equal(t, manualResetConsumePath, r.URL.Path) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				repo.mu.Lock()
				next := snapshotOAuthRefreshAccount(original)
				switch change {
				case "member":
					next.Credentials["chatgpt_user_id"] = "member-b"
				case "workspace":
					next.Credentials["chatgpt_account_id"] = "workspace-b"
				case "fedramp":
					next.Credentials["chatgpt_account_is_fedramp"] = true
				}
				repo.account = next
				repo.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":"reset","windows_reset":1}`))
			}))
			defer server.Close()
			quota := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokens, nil), newQuotaRedirectingFactory(server), nil)
			idem := newInMemoryIdempotencyRepo()
			quota.ConfigureRedemption(NewIdempotencyCoordinator(idem, DefaultIdempotencyConfig()), &redeemLeaseStub{})
			reset, err := quota.ResetCredit(t.Context(), original.ID, "identity-review")
			require.NoError(t, err)
			require.NotNil(t, reset.requestIdentity)
			require.Equal(t, OAuthCredentialIdentity(original.Credentials), OAuthCredentialIdentity(reset.requestIdentity.Credentials))
			encoded, err := json.Marshal(reset)
			require.NoError(t, err)
			for _, secret := range []string{"token-a", "credentials", "requestIdentity", "member-a"} {
				require.NotContains(t, string(encoded), secret)
				for _, record := range idem.data {
					if record.ResponseBody != nil {
						require.NotContains(t, *record.ResponseBody, secret)
					}
				}
			}
			result := RunOpenAIQuotaResetPostProcess(t.Context(), original.ID, reset, unavailableResetQuota{}, &RateLimitService{accountRepo: repo}, repo.GetByID)
			if change == "current" {
				require.True(t, result.AccountStateRecovered)
				require.Equal(t, 1, repo.recoveries)
				require.Equal(t, OpenAIQuotaResetWarningCacheRefreshFailed, result.WarningCode)
			} else {
				require.False(t, result.AccountStateRecovered)
				require.Zero(t, repo.recoveries)
				require.Equal(t, OpenAIQuotaResetWarningAccountRecoveryFailed, result.WarningCode)
			}
		})
	}
}

func TestOpenAIQuotaResetRecoveryRequiresLiveReceipt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result *OpenAIQuotaResetResult
	}{
		{"nil", nil}, {"missing_identity", &OpenAIQuotaResetResult{Code: "reset", WindowsReset: 1}},
		{"replay", &OpenAIQuotaResetResult{Code: "reset", WindowsReset: 1, Replayed: true}},
		{"no_reset", &OpenAIQuotaResetResult{Code: "nothing_to_reset"}},
		{"zero_windows", &OpenAIQuotaResetResult{Code: "reset"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applied, err := (&RateLimitService{}).RecoverOpenAIQuotaReset(t.Context(), 71, tc.result)
			require.NoError(t, err)
			require.False(t, applied)
		})
	}
}

func TestOpenAIQuotaResetRejectedWHAMStopsCreditsWrite(t *testing.T) {
	original := whamIdentityTestAccount(time.Now().UTC())
	current := snapshotOAuthRefreshAccount(original)
	current.Credentials["chatgpt_user_id"] = "member-b"
	repo := &quotaResetIdentityRepo{whamIdentityQueryRepo: whamIdentityQueryRepo{account: current}}
	quota := &OpenAIQuotaService{accountRepo: repo}
	usage := &OpenAIQuotaUsage{queryIdentity: original, RateLimitPresent: true, windowsObservedAt: time.Now().UTC(), RateLimitResetCredits: &OpenAIRateLimitResetCredits{AvailableCount: 7}}
	require.ErrorIs(t, quota.CachePostResetSnapshot(t.Context(), original.ID, usage), errOpenAIQuotaSnapshotRejected)
	require.True(t, repo.whamRejected)
	require.Zero(t, repo.creditWrites)
}

func TestOpenAIQuotaResetCreditsCacheCarriesIdentity(t *testing.T) {
	for _, entry := range []string{"active", "post_reset", "background", "spark"} {
		for _, rejected := range []bool{false, true} {
			t.Run(entry+map[bool]string{false: "/accepted", true: "/rejected"}[rejected], func(t *testing.T) {
				original := whamIdentityTestAccount(time.Now().UTC())
				repo := &quotaResetIdentityRepo{whamIdentityQueryRepo: whamIdentityQueryRepo{account: original}, rejectCredits: rejected}
				usage := &OpenAIQuotaUsage{queryIdentity: original, RateLimitResetCredits: &OpenAIRateLimitResetCredits{AvailableCount: 7}}
				quota := &OpenAIQuotaService{accountRepo: repo}
				var err error
				switch entry {
				case "active":
					err = quota.CacheResetCreditsSnapshot(t.Context(), original.ID, usage)
				case "post_reset":
					err = quota.CachePostResetSnapshot(t.Context(), original.ID, usage)
				default:
					refresh := &OpenAIQuotaSnapshotRefreshService{repo: repo}
					id := original.ID
					if entry == "spark" {
						id++
					}
					err = refresh.persistResetCreditSnapshot(t.Context(), id, usage.queryIdentity, usage.RateLimitResetCredits, time.Now(), false)
				}
				if rejected && (entry == "active" || entry == "post_reset") {
					require.ErrorIs(t, err, errOpenAIQuotaSnapshotRejected)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, 1, repo.creditWrites)
				require.Same(t, original, repo.creditIdentity)
			})
		}
	}
}
