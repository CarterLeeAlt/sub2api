//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestAntigravityGeminiProxyHTTPErrorDisposition(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 422, 429, 500, 502, 503, 504, 529} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			body := fmt.Sprintf(`{"error":{"code":%d,"message":"upstream rejected request"}}`, status)
			svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: status, body: body})
			c, recorder := newGeminiNativeTestContext(t)
			result, err := svc.ForwardGemini(t.Context(), c, geminiSameAccountRetryTestAccount(), "gemini-2.5-flash", "generateContent", false, geminiSignalTestRequest(), false)
			require.Nil(t, result)
			require.Error(t, err)
			require.Equal(t, 1, upstream.calls)
			var failover *UpstreamFailoverError
			shouldFailover := status == 401 || status == 403 || status == 429 || status >= 500
			require.Equal(t, shouldFailover, errors.As(err, &failover))
			if shouldFailover {
				require.Equal(t, status, failover.StatusCode)
				require.JSONEq(t, body, string(failover.ResponseBody))
				require.False(t, c.Writer.Written())
			} else {
				require.Equal(t, status, recorder.Code)
				require.JSONEq(t, body, recorder.Body.String())
				require.True(t, IsResponseCommitted(c))
			}
		})
	}
}

func TestAntigravityGeminiProxyCustomCodesTakePrecedence(t *testing.T) {
	for _, matched := range []bool{false, true} {
		t.Run(fmt.Sprintf("matched=%t", matched), func(t *testing.T) {
			svc, upstream, repo := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: 400, body: `{"error":{"message":"overloaded"}}`})
			account := geminiAPIKeyAccountWithTempRule(map[string]any{
				"error_code": float64(400), "keywords": []any{"overloaded"}, "duration_minutes": float64(10),
			})
			account.Credentials["custom_error_codes_enabled"] = true
			code := 429
			if matched {
				code = 400
			}
			account.Credentials["custom_error_codes"] = []any{float64(code)}
			c, recorder := newGeminiNativeTestContext(t)
			_, err := svc.ForwardGemini(t.Context(), c, account, "gemini-2.5-flash", "generateContent", false, geminiSignalTestRequest(), false)
			require.Error(t, err)
			require.Equal(t, 1, upstream.calls)
			require.Zero(t, repo.tempCalls, "custom codes override temporary unscheduling rules")
			var failover *UpstreamFailoverError
			require.Equal(t, matched, errors.As(err, &failover))
			if matched {
				require.False(t, c.Writer.Written())
			} else {
				require.Equal(t, http.StatusInternalServerError, recorder.Code)
				require.NotContains(t, recorder.Body.String(), "overloaded")
			}
		})
	}
}

func TestAntigravityGeminiProxyCountTokensRetryExhaustion(t *testing.T) {
	svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: 503, body: geminiRetryTest503Body})
	c, recorder := newGeminiNativeTestContext(t)
	result, err := svc.ForwardGemini(t.Context(), c, geminiSameAccountRetryTestAccount(), "gemini-2.5-flash", "countTokens", false, geminiSignalTestRequest(), false)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, upstream.calls)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"totalTokens"`)
	require.Zero(t, result.Usage.InputTokens)
}

func TestAntigravityGeminiProxyRetryCancellation(t *testing.T) {
	svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: 503, body: geminiRetryTest503Body})
	svc.settingService.cfg.Gateway.MaxSameAccountRetriesGemini = 4
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c, _ := newGeminiNativeTestContext(t)
	_, err := svc.ForwardGemini(ctx, c, geminiSameAccountRetryTestAccount(), "gemini-2.5-flash", "generateContent", false, geminiSignalTestRequest(), false)
	require.ErrorIs(t, err, context.Canceled)
	require.LessOrEqual(t, upstream.calls, 1)
	require.False(t, c.Writer.Written())
}

func TestAntigravityGeminiProxyQuotaReset(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wait       time.Duration
	}{
		{"fallback", `{"error":{"message":"quota exhausted"}}`, defaultRateLimit429CooldownSeconds * time.Second},
		{"explicit", `{"error":{"details":[{"metadata":{"quotaResetDelay":"42s"}}]}}`, 42 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &rateLimit429AccountRepoStub{}
			svc, _, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: 429, body: tc.body})
			svc.rateLimitService = NewRateLimitService(repo, nil, &config.Config{}, nil)
			c, _ := newGeminiNativeTestContext(t)
			before := time.Now()
			_, err := svc.ForwardGemini(t.Context(), c, geminiSameAccountRetryTestAccount(), "gemini-2.5-flash", "generateContent", false, geminiSignalTestRequest(), false)
			require.Error(t, err)
			require.Equal(t, 1, repo.rateLimitCalls)
			require.WithinDuration(t, before.Add(tc.wait), repo.lastRateLimitReset, 2*time.Second)
		})
	}
}
