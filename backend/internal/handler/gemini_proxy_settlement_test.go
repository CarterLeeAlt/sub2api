//go:build unit

package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type geminiSettlementBody struct {
	io.Reader
	tailErr error
	onEnd   func()
}

func (r *geminiSettlementBody) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		if r.onEnd != nil {
			r.onEnd()
		}
		return n, r.tailErr
	}
	return n, err
}
func (*geminiSettlementBody) Close() error { return nil }

type geminiSettlementUpstream struct {
	service.HTTPUpstream
	response *http.Response
	calls    int
}

func (u *geminiSettlementUpstream) Do(*http.Request, string, int64, int) (*http.Response, error) {
	u.calls++
	return u.response, nil
}

type geminiSettlementWriteFailure struct{ *httptest.ResponseRecorder }

func (w *geminiSettlementWriteFailure) Write([]byte) (int, error)       { return 0, io.ErrClosedPipe }
func (w *geminiSettlementWriteFailure) WriteString(string) (int, error) { return 0, io.ErrClosedPipe }

func TestGeminiProxyHandlerSettlesDeliveredUsageOnce(t *testing.T) {
	const usage = `,"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2}`
	const image = `"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"aGVsbG8="}}]}`
	const text = `"content":{"parts":[{"text":"drawing"}]}`
	for _, tc := range []struct {
		name, candidate, tail  string
		usage                  bool
		readErr                error
		cancel, writeFail      bool
		jsonBody, jsonArray    bool
		nonStream              bool
		wantImages, wantWrites int
		upstreamFailure        bool
	}{
		{name: "complete image", candidate: image + `,"finishReason":"STOP"`, usage: true, readErr: io.EOF, wantImages: 1, wantWrites: 1},
		{name: "image then upstream error", candidate: image, usage: true, readErr: io.ErrUnexpectedEOF, wantImages: 1, wantWrites: 1, upstreamFailure: true},
		{name: "final usage then upstream error", candidate: text + `,"finishReason":"STOP"`, usage: true, readErr: io.ErrUnexpectedEOF, wantWrites: 1, upstreamFailure: true},
		{name: "premature EOF without image", candidate: text, usage: true, readErr: io.EOF, wantWrites: 1, upstreamFailure: true},
		{name: "STOP without image", candidate: text + `,"finishReason":"STOP"`, usage: true, readErr: io.EOF, wantWrites: 1},
		{name: "relay DONE without image", candidate: text, usage: true, tail: "data: [DONE]\n\n", readErr: io.EOF, wantWrites: 1},
		{name: "no usage upstream error", candidate: text, readErr: io.ErrUnexpectedEOF, upstreamFailure: true},
		{name: "delivered image without token usage", candidate: image, readErr: io.ErrUnexpectedEOF, wantImages: 1, wantWrites: 1, upstreamFailure: true},
		{name: "client cancels with usage", candidate: text, usage: true, readErr: context.Canceled, cancel: true, wantWrites: 1},
		{name: "client cancels without usage", candidate: text, readErr: context.Canceled, cancel: true},
		{name: "image write fails", candidate: image + `,"finishReason":"STOP"`, usage: true, readErr: io.EOF, writeFail: true, wantWrites: 1},
		{name: "image write fails without usage", candidate: image + `,"finishReason":"STOP"`, readErr: io.EOF, writeFail: true},
		{name: "client cancels after image", candidate: image, usage: true, readErr: context.Canceled, cancel: true, wantImages: 1, wantWrites: 1},
		{name: "JSON image relay", candidate: image + `,"finishReason":"STOP"`, usage: true, readErr: io.EOF, jsonBody: true, wantImages: 1, wantWrites: 1},
		{name: "JSON array image relay", candidate: image + `,"finishReason":"STOP"`, usage: true, readErr: io.EOF, jsonBody: true, jsonArray: true, wantImages: 1, wantWrites: 1},
		{name: "repeated image relay", candidate: image, usage: true, tail: `data: {"candidates":[{` + image + `,"finishReason":"STOP"}]}` + "\n\n", readErr: io.EOF, wantImages: 1, wantWrites: 1},
		{name: "two candidates in separate events", candidate: `"index":0,` + image + `,"finishReason":"STOP"`, usage: true, tail: `data: {"candidates":[{"index":1,` + image + `,"finishReason":"STOP"}]}` + "\n\n", readErr: io.EOF, wantImages: 2, wantWrites: 1},
		{name: "nonstream STOP without image", candidate: text + `,"finishReason":"STOP"`, usage: true, readErr: io.EOF, nonStream: true, wantWrites: 1},
		{name: "nonstream image write fails", candidate: image + `,"finishReason":"STOP"`, usage: true, readErr: io.EOF, nonStream: true, writeFail: true, wantWrites: 1},
		{name: "nonstream complete image", candidate: image + `,"finishReason":"STOP"`, usage: true, readErr: io.EOF, nonStream: true, wantImages: 1, wantWrites: 1},
	} {
		for _, pricing := range []struct {
			name       string
			mode       service.BillingMode
			channel    bool
			imagePrice float64
		}{
			{name: "original group image price", imagePrice: 0.25},
			{name: "group image card", mode: service.BillingModeImage, imagePrice: 0.35},
			{name: "group per request card", mode: service.BillingModePerRequest, imagePrice: 0.35},
			{name: "channel image card", mode: service.BillingModeImage, channel: true, imagePrice: 0.40},
			{name: "channel per request card", mode: service.BillingModePerRequest, channel: true, imagePrice: 0.40},
			{name: "explicit group token card", mode: service.BillingModeToken, imagePrice: 0.25},
			{name: "explicit channel token card", mode: service.BillingModeToken, channel: true, imagePrice: 0.25},
		} {
			for _, byImage := range []bool{false, true} {
				for _, oauth := range []bool{false, true} {
					if oauth && tc.jsonBody {
						continue
					} // OAuth uses v1internal SSE, not the relay JSON protocol.
					t.Run(fmt.Sprintf("%s/%s/count_billing=%t/oauth=%t", tc.name, pricing.name, byImage, oauth), func(t *testing.T) {
						gin.SetMode(gin.TestMode)
						cfg := &config.Config{}
						groupID := int64(9400)
						group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformAntigravity, Status: service.StatusActive, RateMultiplier: 1, AllowImageGeneration: true, ImageCountBilling: byImage}
						inputPrice, outputPrice := 0.000001, 0.000002
						if pricing.mode == "" || pricing.mode == service.BillingModeToken {
							group.ImagePrice1K, group.ImagePrice2K, group.ImagePrice4K = &pricing.imagePrice, &pricing.imagePrice, &pricing.imagePrice
						}
						card := service.ChannelModelPricing{Platform: service.PlatformAntigravity, Models: []string{"gemini-3-pro-image"}, BillingMode: pricing.mode, PerRequestPrice: &pricing.imagePrice, InputPrice: &inputPrice, OutputPrice: &outputPrice}
						var channel *service.ChannelService
						if pricing.channel {
							channel = service.NewChannelService(&openAIWSUsageHandlerChannelRepoStub{
								channels:       []service.Channel{{ID: 9404, Name: "gemini billing", Status: service.StatusActive, GroupIDs: []int64{groupID}, ModelPricing: []service.ChannelModelPricing{card}}},
								groupPlatforms: map[int64]string{groupID: service.PlatformAntigravity},
							}, nil, nil, nil, nil)
						} else if pricing.mode != "" {
							group.ModelPricing = []service.ChannelModelPricing{card}
						}
						account := &service.Account{ID: 9401, Platform: service.PlatformAntigravity, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Concurrency: 1,
							Credentials:   map[string]any{"api_key": "fixture", "base_url": "https://relay.example.com", "model_mapping": map[string]any{"gemini-3-pro-image": "gemini-3-pro-image"}},
							AccountGroups: []service.AccountGroup{{AccountID: 9401, GroupID: groupID}}}
						if oauth {
							account.Type = service.AccountTypeOAuth
							account.Credentials["access_token"] = "fixture"
							account.Credentials["project_id"] = "fixture-project"
							account.Credentials["expires_at"] = time.Now().Add(time.Hour).Format(time.RFC3339)
						}
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						payload := `data: {"candidates":[{` + tc.candidate + `}]`
						if tc.usage {
							payload += usage
						}
						payload += "}\n\n" + tc.tail
						if tc.jsonBody || (!oauth && tc.nonStream) {
							payload = strings.TrimSpace(strings.TrimPrefix(payload, "data: "))
							if tc.jsonArray {
								payload = "[" + payload + "]"
							}
						}
						if oauth {
							lines := strings.Split(payload, "\n")
							for i, line := range lines {
								if strings.HasPrefix(line, "data: {") {
									lines[i] = `data: {"response":` + strings.TrimPrefix(line, "data: ") + `}`
								}
							}
							payload = strings.Join(lines, "\n")
						}
						reader := &geminiSettlementBody{Reader: strings.NewReader(payload), tailErr: tc.readErr}
						if tc.cancel {
							reader.onEnd = cancel
						}
						upstream := &geminiSettlementUpstream{response: &http.Response{StatusCode: 200, Header: http.Header{"X-Request-Id": []string{"gemini-settlement"}}, Body: reader}}
						if tc.jsonBody || (!oauth && tc.nonStream) {
							upstream.response.Header.Set("Content-Type", "application/json")
						}
						usageRepo := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 2)}
						billingRepo := &compatStreamUsageBillingRepo{}
						snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account}}, nil, nil, nil, nil)
						billingCache := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
						t.Cleanup(billingCache.Stop)
						billing := service.NewBillingService(cfg, nil)
						resolver := service.NewModelPricingResolver(channel, billing)
						if pricing.channel {
							resolved := resolver.Resolve(t.Context(), service.PricingInput{Model: "gemini-3-pro-image", GroupID: &groupID, Group: group})
							require.Equal(t, service.PricingSourceChannel, resolved.Source)
							require.Equal(t, pricing.mode, resolved.Mode)
						}
						gateway := service.NewGatewayService(nil, &fakeGroupRepo{group: group}, usageRepo, billingRepo, nil, nil, nil, nil, cfg, snapshot, nil, billing, nil, nil, nil, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, channel, resolver, nil, nil, nil)
						pool := newUsageRecordTestPool(t)
						h := &GatewayHandler{gatewayService: gateway, billingCacheService: billingCache, cfg: cfg, maxAccountSwitchesGemini: 3, usageRecordWorkerPool: pool,
							concurrencyHelper:         NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatNone, 0),
							antigravityGatewayService: service.NewAntigravityGatewayService(nil, nil, nil, service.NewAntigravityTokenProvider(nil, nil, nil), nil, upstream, service.NewSettingService(nil, cfg), nil)}
						recorder := httptest.NewRecorder()
						var writer http.ResponseWriter = recorder
						if tc.writeFail {
							writer = &geminiSettlementWriteFailure{recorder}
						}
						var captured *gin.Context
						router := gin.New()
						router.POST("/v1beta/models/*modelAction", func(c *gin.Context) {
							captured = c
							c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 9402, UserID: 9403, GroupID: &groupID, Group: group, User: &service.User{ID: 9403, Balance: 100}})
							c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9403})
							h.GeminiV1BetaModels(c)
						})
						action := "streamGenerateContent"
						if tc.nonStream {
							action = "generateContent"
						}
						request := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3-pro-image:"+action, bytes.NewBufferString(`{"contents":[{"role":"user","parts":[{"text":"draw"}]}]}`)).WithContext(ctx)
						router.ServeHTTP(writer, request)
						pool.Stop() // completion barrier: all submitted settlements have finished.
						require.Equal(t, 1, upstream.calls, "delivered requests must never select another upstream")
						require.Len(t, billingRepo.commands, tc.wantWrites)
						require.Len(t, usageRepo.created, tc.wantWrites)
						if tc.wantWrites > 0 {
							command := billingRepo.commands[0]
							require.Equal(t, tc.wantImages, command.ImageCount)
							if tc.usage {
								require.Equal(t, 10, command.InputTokens)
								require.Equal(t, 2, command.OutputTokens)
							}
							wantCost := pricing.imagePrice * float64(tc.wantImages)
							if pricing.mode == service.BillingModeToken && !byImage {
								wantCost = 0
								if tc.usage {
									wantCost = 10*inputPrice + 2*outputPrice
								}
							}
							require.InDelta(t, wantCost, command.BalanceCost, 1e-9)
							usageLog := <-usageRepo.created
							require.InDelta(t, wantCost, usageLog.ActualCost, 1e-9)
							require.Equal(t, tc.wantImages, usageLog.ImageCount)
						}
						if tc.upstreamFailure {
							errors := service.GetOpsStreamErrors(captured)
							require.Len(t, errors, 1)
							require.True(t, errors[0].CountTowardsSLA)
							require.Equal(t, http.StatusBadGateway, errors[0].IntendedStatus)
						} else {
							require.Empty(t, service.GetOpsStreamErrors(captured))
						}
					})
				}
			}
		}
	}
}
