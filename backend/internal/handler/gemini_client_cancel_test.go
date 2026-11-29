//go:build unit

package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// clientCancelUpstream 模拟上游尚未响应时客户端断开：Do 期间取消请求 context，
// 并按 net/http 的形态返回包裹 context.Canceled 的 *url.Error。
type clientCancelUpstream struct {
	service.HTTPUpstream
	cancel  context.CancelFunc
	calls   atomic.Int32
	lastURL string
}

func (u *clientCancelUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.calls.Add(1)
	u.lastURL = req.URL.String()
	u.cancel()
	return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: context.Canceled}
}

type geminiClientCancelFixture struct {
	handler        *GatewayHandler
	group          *service.Group
	apiKey         *service.APIKey
	upstream       *clientCancelUpstream
	schedulerCache *bucketRecordingSchedulerCache
	ctx            context.Context
}

func newGeminiClientCancelFixture(t *testing.T) *geminiClientCancelFixture {
	t.Helper()
	groupID := int64(9200)
	accountID := int64(9201)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformAntigravity, Status: service.StatusActive}
	account := &service.Account{
		ID:            accountID,
		Platform:      service.PlatformAntigravity,
		Type:          service.AccountTypeAPIKey,
		Credentials:   map[string]any{"api_key": "test-key", "base_url": "https://relay.example.com"},
		Status:        service.StatusActive,
		Schedulable:   true,
		Concurrency:   1,
		Priority:      1,
		AccountGroups: []service.AccountGroup{{AccountID: accountID, GroupID: groupID}},
	}
	schedulerCache := &bucketRecordingSchedulerCache{fakeSchedulerCache: &fakeSchedulerCache{accounts: []*service.Account{account}}}
	h, cleanup := newTestGatewayHandlerWithSchedulerCache(t, group, schedulerCache)
	t.Cleanup(cleanup)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	upstream := &clientCancelUpstream{cancel: cancel}
	settings := service.NewSettingService(nil, &config.Config{})
	h.antigravityGatewayService = service.NewAntigravityGatewayService(nil, nil, nil, nil, nil, upstream, settings, nil)

	apiKey := &service.APIKey{
		ID: 9202, UserID: 9203, GroupID: &groupID, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 9203, Concurrency: 10, Balance: 100},
	}
	return &geminiClientCancelFixture{handler: h, group: group, apiKey: apiKey, upstream: upstream, schedulerCache: schedulerCache, ctx: ctx}
}

// serve 经 ops 错误日志中间件执行请求，返回响应与 ops 队列中的条目数。
func (f *geminiClientCancelFixture) serve(t *testing.T, route, path, body string, call func(*gin.Context)) (*httptest.ResponseRecorder, int64) {
	t.Helper()
	setupOpsErrorLogTestQueue(t, 4)
	ops := service.NewOpsService(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	router.Use(OpsErrorLoggerMiddleware(ops))
	router.POST(route, func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), f.apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: f.apiKey.UserID, Concurrency: 10})
		call(c)
	})

	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req = req.WithContext(context.WithValue(f.ctx, ctxkey.Group, f.group))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec, OpsErrorLogQueueLength()
}

// 原生入口：上游响应前客户端断开，响应未提交，标记 499；纯客户端取消不落 ops 错误日志。
func TestGeminiV1BetaModels_ClientCancelBeforeUpstreamResponseMarks499(t *testing.T) {
	gin.SetMode(gin.TestMode)
	f := newGeminiClientCancelFixture(t)

	rec, opsQueued := f.serve(t,
		"/v1beta/models/*modelAction",
		"/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		f.handler.GeminiV1BetaModels,
	)

	require.Equal(t, int32(1), f.upstream.calls.Load())
	require.Equal(t, statusClientClosedRequest, rec.Code)
	require.Zero(t, rec.Body.Len())
	require.Zero(t, opsQueued)
}

func TestGeminiV1BetaModels_AliasReachesAntigravityUpstream(t *testing.T) {
	for _, route := range []string{"account", "composite", "forced"} {
		t.Run(route, func(t *testing.T) {
			f := newGeminiClientCancelFixture(t)
			f.schedulerCache.accounts[0].Credentials["model_mapping"] = map[string]any{"public-alias": "gemini-2.5-flash"}
			model := "public-alias"
			if route == "composite" {
				f.group.Platform = service.PlatformComposite
				model = "route-alias"
				f.ctx = service.WithCompositeRouteDecision(f.ctx, service.CompositeRouteDecision{
					Matched: true, TargetPlatform: service.PlatformAntigravity, PublicModel: model, UpstreamModel: "public-alias",
				})
			}
			if route == "forced" {
				f.group.Platform = service.PlatformAnthropic
				f.ctx = context.WithValue(f.ctx, ctxkey.ForcePlatform, service.PlatformAntigravity)
			}
			rec, _ := f.serve(t, "/v1beta/models/*modelAction", "/v1beta/models/"+model+":generateContent",
				`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, func(c *gin.Context) {
					if route == "forced" {
						c.Set(string(middleware.ContextKeyForcePlatform), service.PlatformAntigravity)
					}
					f.handler.GeminiV1BetaModels(c)
				})
			require.Equal(t, statusClientClosedRequest, rec.Code, rec.Body.String())
			require.Equal(t, int32(1), f.upstream.calls.Load())
			require.Contains(t, f.upstream.lastURL, "/antigravity/v1beta/models/gemini-2.5-flash:generateContent")
		})
	}
}
