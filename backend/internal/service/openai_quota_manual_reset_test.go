package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	manualResetCreditsPath = "/backend-api/wham/rate-limit-reset-credits"
	manualResetConsumePath = "/backend-api/wham/rate-limit-reset-credits/consume"
)

type manualResetUpstream struct {
	paths       []string
	consumeBody map[string]string
}

// runManualReset serves creditsStatus/creditsBody on the credit list endpoint,
// accepts the consume call, and runs the admin ResetCredit.
func runManualReset(t *testing.T, accountID int64, creditsStatus int, creditsBody string) *manualResetUpstream {
	t.Helper()
	account := &Account{
		ID: accountID, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "account-manual-reset"},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "fake-token"}}
	upstream := &manualResetUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer fake-token", r.Header.Get("Authorization"))
		assert.Equal(t, "account-manual-reset", r.Header.Get("ChatGPT-Account-Id"))
		upstream.paths = append(upstream.paths, r.Method+" "+r.URL.Path)
		w.Header().Set("content-type", "application/json")
		switch r.URL.Path {
		case manualResetCreditsPath:
			w.WriteHeader(creditsStatus)
			_, _ = w.Write([]byte(creditsBody))
		case manualResetConsumePath:
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&upstream.consumeBody)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"code":"reset","windows_reset":1}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokenCache, nil), newQuotaRedirectingFactory(srv), nil)
	svc.ConfigureRedemption(NewIdempotencyCoordinator(newInMemoryIdempotencyRepo(), DefaultIdempotencyConfig()), &redeemLeaseStub{})
	result, err := svc.ResetCredit(context.Background(), account.ID, "manual-reset-confirmation")
	require.NoError(t, err)
	require.Equal(t, "reset", result.Code)
	return upstream
}

func TestResetCreditConsumesEarliestExpiringCredit(t *testing.T) {
	// Listed out of order, with a spent credit that expires even earlier.
	upstream := runManualReset(t, 230, http.StatusOK, `{"available_count":3,"credits":[
		{"id":"credit-dec-26","expires_at":"2026-12-26T00:00:00Z","status":"available"},
		{"id":"credit-spent","expires_at":"2026-12-01T00:00:00Z","status":"used"},
		{"id":"credit-dec-03","expires_at":"2026-12-03T00:00:00Z","status":"available"},
		{"id":"credit-dec-13","expires_at":"2026-12-13T00:00:00Z","status":"available"}]}`)

	require.Equal(t, []string{"GET " + manualResetCreditsPath, "POST " + manualResetConsumePath}, upstream.paths)
	require.Equal(t, "credit-dec-03", upstream.consumeBody["credit_id"])
	require.NotEmpty(t, upstream.consumeBody["redeem_request_id"])
}

func TestResetCreditLetsUpstreamChooseWhenEarliestCreditIsUnknown(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"credit list unavailable", http.StatusNotFound, `{"error":"boom"}`},
		{"count only", http.StatusOK, `{"available_count":1}`},
		{"invalid count", http.StatusOK, `{"available_count":"unknown","credits":[{"id":"credit","expires_at":"2026-12-26T00:00:00Z"}]}`},
		{"missing list entry", http.StatusOK, `{"credits":[null,{"id":"credit","expires_at":"2026-12-26T00:00:00Z"}]}`},
		{"duplicate credit ids", http.StatusOK, `{"credits":[{"id":"credit","expires_at":"2026-12-26T00:00:00Z"},{"id":"credit","expires_at":"2026-12-03T00:00:00Z"}]}`},
		{"earliest credit has no id", http.StatusOK, `{"credits":[
			{"id":"credit-late","expires_at":"2026-12-26T00:00:00Z"},
			{"expires_at":"2026-12-03T00:00:00Z"}]}`},
		{"an available credit has no expiry", http.StatusOK, `{"credits":[
			{"id":"credit-late","expires_at":"2026-12-26T00:00:00Z"},
			{"id":"credit-unknown"}]}`},
		{"fewer credits listed than available", http.StatusOK, `{"available_count":2,"credits":[
			{"id":"credit-late","expires_at":"2026-12-26T00:00:00Z"}]}`},
		{"expiry does not parse", http.StatusOK, `{"credits":[
			{"id":"credit-late","expires_at":"2026-12-26T00:00:00Z"},
			{"id":"credit-odd","expires_at":"next week"}]}`},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := runManualReset(t, int64(240+i), tc.status, tc.body)

			require.Equal(t, []string{"GET " + manualResetCreditsPath, "POST " + manualResetConsumePath}, upstream.paths)
			require.NotContains(t, upstream.consumeBody, "credit_id")
			require.NotEmpty(t, upstream.consumeBody["redeem_request_id"])
		})
	}
}
