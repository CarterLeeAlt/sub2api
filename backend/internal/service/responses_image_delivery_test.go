//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type responsesImageDeliveryWriter struct {
	*httptest.ResponseRecorder
	failWrite     bool
	failFlush     bool
	failContains  string
	shortContains string
	flushes       int
	failFlushAt   int
	failFlushOn   string
	onImageFlush  func()
}

func (w *responsesImageDeliveryWriter) Write(data []byte) (int, error) {
	if w.failWrite {
		return 0, io.ErrClosedPipe
	}
	if w.failContains != "" && strings.Contains(string(data), w.failContains) {
		return 0, io.ErrClosedPipe
	}
	if w.shortContains != "" && strings.Contains(string(data), w.shortContains) {
		return w.ResponseRecorder.Write(data[:len(data)/2])
	}
	return w.ResponseRecorder.Write(data)
}

func (w *responsesImageDeliveryWriter) WriteString(data string) (int, error) {
	return w.Write([]byte(data))
}

func (w *responsesImageDeliveryWriter) FlushError() error {
	w.flushes++
	if w.failFlush || w.flushes == w.failFlushAt || (w.failFlushOn != "" && strings.Contains(w.Body.String(), w.failFlushOn)) {
		return io.ErrClosedPipe
	}
	w.Flush()
	if w.onImageFlush != nil && strings.Contains(w.Body.String(), "image-one") {
		w.onImageFlush()
	}
	return nil
}

func TestResponsesImageDeliveryStreamingCountsOnlyFlushedOutputs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	first := `{"id":"img_1","type":"image_generation_call","status":"completed","result":"image-one","size":"1024x1024"}`
	second := `{"id":"img_2","type":"image_generation_call","status":"completed","result":"image-two","size":"1536x1024"}`
	stream := fmt.Sprintf("data: {\"type\":\"response.image_generation_call.partial_image\",\"partial_image_b64\":\"preview\"}\n\ndata: {\"type\":\"response.output_item.done\",\"item\":%s}\n\ndata: {\"type\":\"response.output_item.done\",\"item\":%s}\n\ndata: {\"type\":\"response.output_item.done\",\"item\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_image\",\"output\":[%s,%s],\"usage\":{\"input_tokens\":4,\"output_tokens\":8}}}\n\n", first, first, second, first, second)
	for _, passthrough := range []bool{false, true} {
		for _, platform := range []string{PlatformOpenAI, PlatformGrok} {
			for _, outcome := range []struct {
				name   string
				writer responsesImageDeliveryWriter
				want   int
			}{
				{name: "success and duplicate terminal", want: 2},
				{name: "first image write failure", writer: responsesImageDeliveryWriter{failContains: "image-one"}},
				{name: "second image write failure", writer: responsesImageDeliveryWriter{failContains: "image-two"}, want: 1},
				{name: "first image short write", writer: responsesImageDeliveryWriter{shortContains: "image-one"}},
				{name: "second image short write", writer: responsesImageDeliveryWriter{shortContains: "image-two"}, want: 1},
				{name: "all flushes fail", writer: responsesImageDeliveryWriter{failFlush: true}},
				{name: "second image flush failure", writer: responsesImageDeliveryWriter{failFlushOn: "image-two"}, want: 1},
			} {
				t.Run(fmt.Sprintf("passthrough=%t/%s/%s", passthrough, platform, outcome.name), func(t *testing.T) {
					writer := outcome.writer
					writer.ResponseRecorder = httptest.NewRecorder()
					c, _ := gin.CreateTestContext(&writer)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
					svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
					account := &Account{ID: 1, Platform: platform, Type: AccountTypeAPIKey}
					body := io.NopCloser(strings.NewReader(stream))
					if outcome.want == 1 {
						// Hold the second output upstream until the first image has
						// actually flushed. A burst still in the buffer is not delivery.
						gate := make(chan struct{})
						var once sync.Once
						release := func() { once.Do(func() { close(gate) }) }
						writer.onImageFlush = release
						deadline, cancel := context.WithTimeout(t.Context(), 3*time.Second)
						defer cancel()
						stop := context.AfterFunc(deadline, release)
						defer stop()
						split := strings.Index(stream, "data: {\"type\":\"response.output_item.done\",\"item\":"+second)
						require.Positive(t, split)
						body = &stagedOpenAISSEReadCloser{segments: [][]byte{[]byte(stream[:split]), []byte(stream[split:])}, gates: []<-chan struct{}{nil, gate}}
					}
					upstream := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}
					var count int
					var sizes []string
					var observed bool
					var usage *OpenAIUsage
					if passthrough {
						result, err := svc.handleStreamingResponsePassthrough(context.Background(), upstream, c, account, time.Now(), "gpt-5", "gpt-5")
						require.NoError(t, err)
						count, sizes, observed, usage = result.imageCount, result.imageOutputSizes, result.imageOutputObserved, result.usage
					} else {
						result, err := svc.handleStreamingResponse(context.Background(), upstream, c, account, time.Now(), "gpt-5", "gpt-5")
						require.NoError(t, err)
						count, sizes, observed, usage = result.imageCount, result.imageOutputSizes, result.imageOutputObserved, result.usage
					}
					require.True(t, observed, "zero delivery must retain the image-price selection fact")
					require.Equal(t, outcome.want, count)
					require.Len(t, sizes, outcome.want)
					require.Equal(t, 4, usage.InputTokens)
					require.Equal(t, 8, usage.OutputTokens)
				})
			}
		}
	}
}

func TestResponsesImageDeliveryForwardAndPriceCards(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := `{"id":"resp_priced_image","object":"response","status":"completed","output":[{"id":"img_1","type":"image_generation_call","status":"completed","result":"image-one","size":"1024x1024"}],"usage":{"input_tokens":4,"output_tokens":8}}`
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for _, failed := range []bool{false, true} {
				t.Run(fmt.Sprintf("passthrough=%t/stream=%t/failed=%t", passthrough, stream, failed), func(t *testing.T) {
					body, contentType := response, "application/json"
					if stream {
						body, contentType = "data: {\"type\":\"response.completed\",\"response\":"+response+"}\n\n", "text/event-stream"
					}
					upstream := &httpUpstreamRecorder{onRequest: func(*http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
					}}
					gateway := newOpenAIImageGenerationControlTestService(upstream)
					c, _ := newOpenAIImageGenerationControlTestContext(true, "image-delivery-test")
					writer := &responsesImageDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), failWrite: failed}
					writerContext, _ := gin.CreateTestContext(writer)
					c.Writer = writerContext.Writer
					account := newOpenAIImageGenerationControlTestAccount()
					account.Extra = map[string]any{"openai_passthrough": passthrough}
					request := []byte(fmt.Sprintf(`{"model":"gpt-5.4","input":"draw an image","tools":[{"type":"image_generation","model":"gpt-image-2","size":"1024x1024"}],"stream":%t}`, stream))
					result, err := gateway.Forward(t.Context(), c, account, request)
					require.NoError(t, err)
					require.NotNil(t, result)
					require.True(t, result.ImageOutputObserved)
					require.False(t, result.ImageEndpoint, "Responses must retain mixed text/image pricing semantics")
					require.Equal(t, "gpt-image-2", result.BillingModel)
					wantImages := 1
					if failed {
						wantImages = 0
					}
					require.Equal(t, wantImages, result.ImageCount)
					for _, mode := range []BillingMode{BillingModeImage, BillingModePerRequest, BillingModeToken} {
						for _, forceImageCount := range []bool{false, true} {
							billing := newOpenAIRecordUsageServiceForTest(&openAIRecordUsageLogRepoStub{}, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
							billing.resolver = NewModelPricingResolver(nil, billing.billingService)
							group := &Group{ID: 4242, Platform: PlatformOpenAI, Hydrated: true, Status: StatusActive, RateMultiplier: 1, ImageRateMultiplier: 1, ImageCountBilling: forceImageCount,
								ModelPricing: []ChannelModelPricing{{Models: []string{"gpt-image-2"}, BillingMode: mode, PerRequestPrice: testPtrFloat64(0.25), InputPrice: testPtrFloat64(0.001), OutputPrice: testPtrFloat64(0.002)}}}
							copy := *result
							prepared, err := billing.prepareUsage(t.Context(), &OpenAIRecordUsageInput{Result: &copy, User: &User{ID: 9}, Account: account, APIKey: &APIKey{ID: 7, GroupID: &group.ID, Group: group}})
							require.NoError(t, err)
							want := float64(wantImages) * 0.25
							if mode == BillingModeToken {
								want = 4*0.001 + 8*0.002
							}
							require.InDelta(t, want, prepared.log.ActualCost, 1e-12, "mode=%s forced=%t", mode, forceImageCount)
						}
					}
				})
			}
		}
	}
}

func TestResponsesImageDeliveryFailedWritesKeepTokensWithoutBillableImages(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := `{"id":"resp_image","object":"response","status":"completed","output":[{"id":"img_1","type":"image_generation_call","status":"completed","result":"image-one","size":"1024x1024"}],"usage":{"input_tokens":4,"output_tokens":8}}`
	stream := fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", response)
	for _, route := range []string{"native stream", "passthrough stream", "native JSON", "passthrough JSON", "native SSE to JSON", "passthrough SSE to JSON"} {
		t.Run(route, func(t *testing.T) {
			writer := &responsesImageDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), failWrite: true}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
			account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
			body, contentType := response, "application/json"
			if strings.Contains(route, "stream") || strings.Contains(route, "SSE") {
				body, contentType = stream, "text/event-stream"
			}
			upstream := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}
			var count int
			var usage *OpenAIUsage
			switch route {
			case "native stream":
				result, _ := svc.handleStreamingResponse(context.Background(), upstream, c, account, time.Now(), "gpt-5", "gpt-5")
				require.NotNil(t, result)
				count, usage = result.imageCount, result.usage
			case "passthrough stream":
				result, _ := svc.handleStreamingResponsePassthrough(context.Background(), upstream, c, account, time.Now(), "gpt-5", "gpt-5")
				require.NotNil(t, result)
				count, usage = result.imageCount, result.usage
			case "native JSON", "native SSE to JSON":
				result, _ := svc.handleNonStreamingResponse(context.Background(), upstream, c, account, "gpt-5", "gpt-5")
				require.NotNil(t, result)
				count, usage = result.imageCount, result.usage
			default:
				result, _ := svc.handleNonStreamingResponsePassthrough(context.Background(), upstream, c, account, "gpt-5", "gpt-5")
				require.NotNil(t, result)
				count, usage = result.imageCount, result.usage
			}
			require.NotNil(t, usage)
			require.Equal(t, 4, usage.InputTokens)
			require.Equal(t, 8, usage.OutputTokens)
			require.Empty(t, writer.Body.String())
			require.Zero(t, count, "unwritten images cannot consume a per-image price card")
		})
	}
}

func TestResponsesImageDeliveryCompactBridgeRetainsFlushErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			writer := &responsesImageDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), failFlush: true}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", nil)
			MarkOpenAICompactClientStream(c)
			stop := StartOpenAICompactSSEKeepalive(c, time.Hour)
			defer stop()
			body := `{"id":"resp_image","output":[{"id":"img_1","type":"image_generation_call","result":"image-one"}],"usage":{"input_tokens":4,"output_tokens":8}}`
			response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
			if passthrough {
				result, err := svc.handleNonStreamingResponsePassthrough(t.Context(), response, c, &Account{ID: 1}, "gpt-5", "gpt-5")
				require.NoError(t, err)
				require.True(t, result.imageOutputObserved)
				require.Zero(t, result.imageCount)
				require.Equal(t, 4, result.usage.InputTokens)
			} else {
				result, err := svc.handleNonStreamingResponse(t.Context(), response, c, &Account{ID: 1}, "gpt-5", "gpt-5")
				require.NoError(t, err)
				require.True(t, result.imageOutputObserved)
				require.Zero(t, result.imageCount)
				require.Equal(t, 4, result.usage.InputTokens)
			}
			require.ErrorIs(t, c.Errors.Last(), io.ErrClosedPipe)
		})
	}
}

func TestResponsesImageDeliveryJSONShortWritesRetainUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, passthrough := range []bool{false, true} {
		for _, fromSSE := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/fromSSE=%t", passthrough, fromSSE), func(t *testing.T) {
				writer := &responsesImageDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), shortContains: "image-one"}
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				body := `{"id":"resp_image","output":[{"id":"img_1","type":"image_generation_call","result":"image-one"}],"usage":{"input_tokens":4,"output_tokens":8}}`
				contentType := "application/json"
				if fromSSE {
					body, contentType = "data: {\"type\":\"response.completed\",\"response\":"+body+"}\n\n", "text/event-stream"
				}
				response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
				if passthrough {
					result, err := svc.handleNonStreamingResponsePassthrough(t.Context(), response, c, &Account{ID: 1}, "gpt-5", "gpt-5")
					require.NoError(t, err)
					require.True(t, result.imageOutputObserved)
					require.Zero(t, result.imageCount)
					require.Equal(t, 4, result.usage.InputTokens)
				} else {
					result, err := svc.handleNonStreamingResponse(t.Context(), response, c, &Account{ID: 1}, "gpt-5", "gpt-5")
					require.NoError(t, err)
					require.True(t, result.imageOutputObserved)
					require.Zero(t, result.imageCount)
					require.Equal(t, 4, result.usage.InputTokens)
				}
				require.ErrorIs(t, c.Errors.Last(), io.ErrShortWrite)
			})
		}
	}
}
