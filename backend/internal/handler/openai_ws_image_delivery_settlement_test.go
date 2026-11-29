//go:build unit

package handler

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const wsSettlementImage = `{"id":"image_delivery","type":"image_generation_call","status":"completed","result":"complete-image","size":"1024x1024"}`
const wsSettlementUsage = `{"input_tokens":13,"output_tokens":21,"output_tokens_details":{"image_tokens":17}}`

type wsSettlementBillingCache struct{ *handlerInflightCache }

func (c *wsSettlementBillingCache) DeductUserBalance(_ context.Context, _ int64, amount float64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.balance -= amount
	return nil
}

func newWSImageSettlementHandler(t *testing.T, mode string, interrupted, image, byImage bool, terminalErrors ...string) (*OpenAIGatewayHandler, *service.APIKey, <-chan *service.UsageLog, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		frames := []string{
			`{"type":"response.created","response":{"id":"resp_settlement","model":"gpt-5.4","usage":` + wsSettlementUsage + `}}`,
			`{"type":"response.output_text.delta","delta":"drawing"}`,
		}
		output := `[]`
		if image {
			frames = append(frames, `{"type":"response.output_item.done","item":`+wsSettlementImage+`}`)
			output = `[` + wsSettlementImage + `]`
		}
		if len(terminalErrors) > 0 {
			frames = append(frames, `{"type":"error","error":{"code":"`+terminalErrors[0]+`","message":"request denied"},"usage":`+wsSettlementUsage+`}`)
		} else if !interrupted {
			frames = append(frames, `{"type":"response.completed","response":{"id":"resp_settlement","model":"gpt-5.4","output":`+output+`,"usage":`+wsSettlementUsage+`}}`)
		}
		// HTTP handlers retain their HTTP transport policy; native WS handlers
		// use the same fixture frames over actual WebSocket connections.
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, frame := range frames {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
			}
			return
		}
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		for _, frame := range frames {
			if err := conn.Write(ctx, coderws.MessageText, []byte(frame)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	cfg := &config.Config{RunMode: config.RunModeStandard}
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = mode
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.EventFlushBatchSize = 1
	repo := &openAIWSUsageHandlerAccountRepoStub{account: service.Account{ID: 9901, Name: "image-delivery", Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"api_key": "sk-test", "base_url": upstream.URL}, Extra: map[string]any{"openai_apikey_responses_websockets_v2_enabled": true, "openai_apikey_responses_websockets_v2_mode": mode}}}
	usageRepo := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
	balanceCache := &wsSettlementBillingCache{newHandlerInflightCache(100)}
	billing := service.NewBillingCacheService(balanceCache, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	charges := &compatStreamUsageBillingRepo{}
	t.Cleanup(func() {
		billing.Stop()
		charges.mu.Lock()
		defer charges.mu.Unlock()
		require.Len(t, charges.commands, 1, "one request must apply one billing command")
		require.Equal(t, 13, charges.commands[0].InputTokens)
		require.Equal(t, 21, charges.commands[0].OutputTokens)
		balance, err := balanceCache.GetUserBalance(context.Background(), 1701)
		require.NoError(t, err)
		require.InDelta(t, 100-charges.commands[0].BalanceCost, balance, 1e-8, "cache worker must finish exactly one deduction before cleanup returns")
	})
	pricing := service.NewBillingService(cfg, nil)
	gateway := service.NewOpenAIGatewayService(repo, usageRepo, charges, nil, nil, nil, nil, cfg, nil, nil, pricing, nil, billing, &compositeWSHTTPUpstream{}, &service.DeferredService{}, nil, nil, service.NewModelPricingResolver(nil, pricing), nil, nil, nil, nil)
	t.Cleanup(gateway.CloseOpenAIWSPool)
	groupID := int64(4201)
	price := .25
	key := &service.APIKey{ID: 1801, Key: "sk-image-delivery", Status: service.StatusActive, GroupID: &groupID, User: &service.User{ID: 1701, Status: service.StatusActive, Concurrency: 1}, Group: &service.Group{ID: groupID, Status: service.StatusActive, Platform: service.PlatformOpenAI, RateMultiplier: 1, AllowImageGeneration: true, ImageCountBilling: byImage, ImagePrice1K: &price, ImagePrice2K: &price}}
	key.Group.Hydrated = true
	key.UserID = key.User.ID
	key.User.Balance = 100
	if byImage {
		key.Group.ModelPricing = []service.ChannelModelPricing{{Platform: service.PlatformOpenAI, Models: []string{"gpt-image-2", "gpt-5.4"}, BillingMode: service.BillingModeImage, PerRequestPrice: &price}}
	} else {
		key.Group.ModelPricing = []service.ChannelModelPricing{{Platform: service.PlatformOpenAI, Models: []string{"gpt-image-2", "gpt-5.4"}, BillingMode: service.BillingModeToken, InputPrice: &price, OutputPrice: &price, ImageOutputPrice: &price}}
	}
	apiKeys := service.NewAPIKeyService(&openAIWSUsageHandlerAPIKeyRepo{key: key}, nil, nil, nil, nil, nil, cfg)
	cache := &concurrencyCacheMock{acquireUserSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil }, acquireAccountSlotFn: func(context.Context, int64, int, string) (bool, error) { return true, nil }}
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(cache), billing, apiKeys, nil, nil, nil, nil, cfg)
	return h, key, usageRepo.created, calls
}

func setWSImageSettlementIdentity(c *gin.Context, key *service.APIKey) {
	c.Set(string(middleware.ContextKeyAPIKey), key)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: key.User.ID, Concurrency: 1})
}

type wsSettlementFailedWriter struct{ *httptest.ResponseRecorder }

func (w wsSettlementFailedWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestResponsesImageDeliveryErrorSettlesOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, byImage := range []bool{true, false} {
		for _, tc := range []struct {
			name                string
			stream, interrupted bool
			wantImages          int
		}{
			{name: "nonstream_write_failed"},
			{name: "stream_write_failed", stream: true},
			{name: "stream_upstream_interrupted", stream: true, interrupted: true, wantImages: 1},
			{name: "nonstream_upstream_interrupted", interrupted: true, wantImages: 1},
		} {
			t.Run(fmt.Sprintf("by_image_%v/%s", byImage, tc.name), func(t *testing.T) {
				h, key, logs, calls := newWSImageSettlementHandler(t, service.OpenAIWSIngressModeCtxPool, tc.interrupted, true, byImage)
				var writer http.ResponseWriter = httptest.NewRecorder()
				if !tc.interrupted {
					writer = wsSettlementFailedWriter{httptest.NewRecorder()}
				}
				c, _ := gin.CreateTestContext(writer)
				setWSImageSettlementIdentity(c, key)
				c.Request = httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"gpt-5.4","stream":%v,"input":"draw","tools":[{"type":"image_generation","model":"gpt-image-2","size":"1024x1024"}]}`, tc.stream)))
				c.Request.Header.Set("Content-Type", "application/json")
				h.Responses(c)
				if tc.interrupted {
					recorder, ok := writer.(*httptest.ResponseRecorder)
					require.True(t, ok, "successful delivery must use the response recorder")
					require.Contains(t, recorder.Body.String(), "complete-image", "reconstructed responses must actually deliver the billed image")
				}
				select {
				case log := <-logs:
					require.Equal(t, 13, log.InputTokens)
					require.Equal(t, 21, log.OutputTokens)
					require.Equal(t, tc.wantImages, log.ImageCount)
					if byImage {
						require.InDelta(t, float64(tc.wantImages)*.25, log.ActualCost, 1e-10)
					} else {
						require.Positive(t, log.ActualCost)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("known upstream usage was discarded")
				}
				require.Empty(t, logs, "one failed request must create one usage row")
				require.EqualValues(t, 1, calls.Load(), "a retained result must prevent retry")
			})
		}
	}
}

func TestResponsesWSImageDeliveryInterruptedTurnSettlesOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{service.OpenAIWSIngressModeCtxPool, service.OpenAIWSIngressModePassthrough} {
		for _, image := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/image_%v", mode, image), func(t *testing.T) {
				h, key, logs, calls := newWSImageSettlementHandler(t, mode, true, image, false)
				done := make(chan struct{})
				router := gin.New()
				router.Use(func(c *gin.Context) { setWSImageSettlementIdentity(c, key) })
				router.GET("/openai/v1/responses", func(c *gin.Context) { defer close(done); h.ResponsesWebSocket(c) })
				server := httptest.NewServer(router)
				defer server.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/openai/v1/responses", nil)
				require.NoError(t, err)
				defer func() { _ = client.CloseNow() }()
				require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.4","input":"draw","tools":[{"type":"image_generation","model":"gpt-image-2","size":"1024x1024"}]}`)))
				for {
					if _, _, err := client.Read(ctx); err != nil {
						break
					}
				}
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("handler did not finish")
				}
				select {
				case log := <-logs:
					require.Equal(t, 13, log.InputTokens)
					require.Equal(t, 21, log.OutputTokens)
					wantImages := 0
					if image {
						wantImages = 1
					}
					require.Equal(t, wantImages, log.ImageCount)
				case <-ctx.Done():
					t.Fatal("interrupted turn usage was discarded")
				}
				require.Empty(t, logs, "one interrupted turn must create one usage row")
				require.EqualValues(t, 1, calls.Load())
			})
		}
	}
}

func TestResponsesImageDeliveryCyberErrorSettlesOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, key, logs, calls := newWSImageSettlementHandler(t, service.OpenAIWSIngressModeCtxPool, false, true, false, "cyber_policy")
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	setWSImageSettlementIdentity(c, key)
	c.Request = httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"gpt-5.4","stream":true,"input":"draw","tools":[{"type":"image_generation","model":"gpt-image-2","size":"1024x1024"}]}`))
	h.Responses(c)
	require.Contains(t, recorder.Body.String(), "complete-image", "the image was delivered before the cyber error")
	select {
	case log := <-logs:
		require.Equal(t, 13, log.InputTokens)
		require.Equal(t, 21, log.OutputTokens)
		require.Equal(t, 1, log.ImageCount)
		require.Equal(t, service.RequestTypeCyberBlocked, log.RequestType)
		require.Positive(t, log.ActualCost, "known upstream tokens must remain billable after the cyber error")
	case <-time.After(3 * time.Second):
		t.Fatal("cyber error usage was discarded")
	}
	require.Never(t, func() bool { return len(logs) > 0 }, 100*time.Millisecond, time.Millisecond, "cyber fallback must not duplicate a retained result")
	require.EqualValues(t, 1, calls.Load())
}
