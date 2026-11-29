//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Antigravity Gemini 原生转发对每个上游错误响应只检查一次错误策略：
//   - 重试循环内已检查的最终响应，循环外的错误处理复用该结果；
//   - Antigravity 的账号级 401 暂停时长由显式规则控制；
//   - 重试后的最终响应仍须检查对应的错误策略。
// ---------------------------------------------------------------------------

type geminiSingleCheckRepoStub struct {
	errorPolicyRepoStub
	tempReason string
}

func (r *geminiSingleCheckRepoStub) SetTempUnschedulable(_ context.Context, _ int64, _ time.Time, reason string) error {
	r.tempCalls++
	r.tempReason = reason
	return nil
}

func (r *geminiSingleCheckRepoStub) GetByID(_ context.Context, id int64) (*Account, error) {
	return &Account{ID: id, TempUnschedulableReason: r.tempReason}, nil
}

type geminiSequenceUpstreamResponse struct {
	status int
	body   string
}

type geminiSequenceUpstreamStub struct {
	responses []geminiSequenceUpstreamResponse
	calls     int
}

func (s *geminiSequenceUpstreamStub) Do(*http.Request, string, int64, int) (*http.Response, error) {
	r := s.responses[min(s.calls, len(s.responses)-1)]
	s.calls++
	return &http.Response{
		StatusCode: r.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(r.body)),
	}, nil
}

func (s *geminiSequenceUpstreamStub) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return s.Do(req, proxyURL, accountID, concurrency)
}

func newGeminiSingleCheckService(responses ...geminiSequenceUpstreamResponse) (*AntigravityGatewayService, *geminiSequenceUpstreamStub, *geminiSingleCheckRepoStub) {
	repo := &geminiSingleCheckRepoStub{}
	rateLimit := NewRateLimitService(repo, nil, &config.Config{}, nil)
	upstream := &geminiSequenceUpstreamStub{responses: responses}
	svc := &AntigravityGatewayService{
		accountRepo:      repo,
		httpUpstream:     upstream,
		rateLimitService: rateLimit,
		settingService:   &SettingService{cfg: &config.Config{}},
	}
	return svc, upstream, repo
}

func geminiAPIKeyAccountWithTempRule(rule map[string]any) *Account {
	return &Account{
		ID:       830,
		Platform: PlatformAntigravity,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"base_url":                   "https://relay.example.com",
			"api_key":                    "test-key",
			"temp_unschedulable_enabled": true,
			"temp_unschedulable_rules":   []any{rule},
		},
	}
}

const geminiSingleCheck401Body = `{"error":{"code":401,"message":"API key expired. Please renew the API key.","status":"UNAUTHENTICATED"}}`

func geminiAccountScoped401Rule() map[string]any {
	return map[string]any{
		"error_code":       float64(401),
		"keywords":         []any{"expired"},
		"duration_minutes": float64(30),
		"scope":            TempUnschedScopeAccount,
	}
}

// geminiSingleCheckForwarders 覆盖流式与非流式请求的错误策略。
var geminiSingleCheckForwarders = []struct {
	name    string
	forward func(t *testing.T, svc *AntigravityGatewayService, account *Account) (error, *gin.Context)
}{
	{
		name: "native",
		forward: func(t *testing.T, svc *AntigravityGatewayService, account *Account) (error, *gin.Context) {
			c, _ := newGeminiNativeTestContext(t)
			_, err := svc.ForwardGemini(context.Background(), c, account, "gemini-2.5-flash", "generateContent", false,
				[]byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`), false)
			return err, c
		},
	},
	{
		name: "stream",
		forward: func(t *testing.T, svc *AntigravityGatewayService, account *Account) (error, *gin.Context) {
			c, _ := newGeminiNativeTestContext(t)
			_, err := svc.ForwardGemini(context.Background(), c, account, "gemini-2.5-flash", "streamGenerateContent", true,
				[]byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`), false)
			return err, c
		},
	},
}

func TestGeminiForward_First401RuleHitOnlyTempUnschedules(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, fw := range geminiSingleCheckForwarders {
		t.Run(fw.name, func(t *testing.T) {
			svc, upstream, repo := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusUnauthorized, body: geminiSingleCheck401Body})

			err, _ := fw.forward(t, svc, geminiAPIKeyAccountWithTempRule(geminiAccountScoped401Rule()))

			var failoverErr *UpstreamFailoverError
			require.True(t, errors.As(err, &failoverErr), "规则命中应换号，got %T: %v", err, err)
			require.Equal(t, http.StatusUnauthorized, failoverErr.StatusCode)
			require.Equal(t, 1, upstream.calls)
			require.Equal(t, 1, repo.tempCalls, "首次 401 命中规则应临时不可调度")
			require.Zero(t, repo.setErrCalls, "首次 401 命中规则不应升级为 error")
		})
	}
}

func TestAntigravityGeminiForward_Repeated401RetainsExplicitRule(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, fw := range geminiSingleCheckForwarders {
		t.Run(fw.name, func(t *testing.T) {
			svc, _, repo := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusUnauthorized, body: geminiSingleCheck401Body})
			repo.tempReason = `{"until_unix":1,"triggered_at_unix":1,"status_code":401,"matched_keyword":"expired","rule_index":0,"scope":"account"}`

			_, _ = fw.forward(t, svc, geminiAPIKeyAccountWithTempRule(geminiAccountScoped401Rule()))

			require.Equal(t, 1, repo.tempCalls, "Antigravity 的重复 401 仍按显式规则暂停")
			require.Zero(t, repo.setErrCalls)
		})
	}
}

func TestGeminiForward_RetriedFinalResponseChecksPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if testing.Short() {
		t.Skip("包含一次 1s 的重试退避")
	}
	// 第一次 503 重试后，第二次 400 命中账号规则。
	svc, upstream, repo := newGeminiSingleCheckService(
		geminiSequenceUpstreamResponse{status: http.StatusServiceUnavailable, body: `{"error":{"code":503,"message":"backend busy","status":"UNAVAILABLE"}}`},
		geminiSequenceUpstreamResponse{status: http.StatusBadRequest, body: `{"error":{"code":400,"message":"quota project misconfigured","status":"FAILED_PRECONDITION"}}`},
	)
	svc.settingService.cfg.Gateway.MaxSameAccountRetriesGemini = 1
	account := geminiAPIKeyAccountWithTempRule(map[string]any{
		"error_code":       float64(400),
		"keywords":         []any{"misconfigured"},
		"duration_minutes": float64(30),
		"scope":            TempUnschedScopeAccount,
	})
	err, _ := geminiSingleCheckForwarders[0].forward(t, svc, account)

	var failoverErr *UpstreamFailoverError
	require.True(t, errors.As(err, &failoverErr), "400 规则命中应换号，got %T: %v", err, err)
	require.Equal(t, 2, upstream.calls)
	require.Equal(t, 1, repo.tempCalls, "最终响应应只应用一次账号规则")
}
