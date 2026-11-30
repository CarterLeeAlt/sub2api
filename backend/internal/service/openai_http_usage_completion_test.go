//go:build unit

package service

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type openAICompletionSlowWriter struct {
	gin.ResponseWriter
	once      sync.Once
	fail      bool
	completed time.Time
}

type openAICompletionDelayedReader struct {
	io.Reader
	once sync.Once
}

func (r *openAICompletionDelayedReader) Read(p []byte) (int, error) {
	r.once.Do(func() { time.Sleep(time.Hour) })
	return r.Reader.Read(p)
}

func (w *openAICompletionSlowWriter) delay() {
	w.once.Do(func() {
		// synctest 推进虚拟时间，模拟下游写入跨过额度重置点，无实际等待。
		time.Sleep(2 * time.Hour)
		w.completed = time.Now()
	})
}

func (w *openAICompletionSlowWriter) Write(p []byte) (int, error) {
	w.delay()
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseWriter.Write(p)
}

func (w *openAICompletionSlowWriter) WriteString(p string) (int, error) {
	return w.Write([]byte(p))
}

func (w *openAICompletionSlowWriter) Flush() {
	w.delay()
	w.ResponseWriter.Flush()
}

type openAIHTTPCompletionPath struct {
	name string
	json bool
	raw  bool
	run  func(*OpenAIGatewayService, *gin.Context, *http.Response, *Account, time.Time) (*OpenAIForwardResult, error)
}

func openAIHTTPCompletionPaths() []openAIHTTPCompletionPath {
	wrap := func(usage *OpenAIUsage, err error) (*OpenAIForwardResult, error) {
		if usage == nil {
			return nil, err
		}
		return &OpenAIForwardResult{Model: "gpt-5.4", Usage: *usage, UpstreamEndpoint: "/v1/responses"}, err
	}
	return []openAIHTTPCompletionPath{
		{"responses_json", true, false, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			result, err := s.handleNonStreamingResponse(c.Request.Context(), r, c, a, "gpt-5.4", "gpt-5.4")
			if result == nil {
				return nil, err
			}
			return wrap(result.usage, err)
		}},
		{"passthrough_json", true, false, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			result, err := s.handleNonStreamingResponsePassthrough(c.Request.Context(), r, c, a, "gpt-5.4", "gpt-5.4")
			if result == nil {
				return nil, err
			}
			return wrap(result.usage, err)
		}},
		{"raw_chat_json", true, true, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			return s.bufferRawChatCompletions(c, r, a, "gpt-5.4", "gpt-5.4", "gpt-5.4", nil, nil, at)
		}},
		{"responses_sse", false, false, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			result, err := s.handleStreamingResponse(c.Request.Context(), r, c, a, at, "gpt-5.4", "gpt-5.4")
			if result == nil {
				return nil, err
			}
			return wrap(result.usage, err)
		}},
		{"passthrough_sse", false, false, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			result, err := s.handleStreamingResponsePassthrough(c.Request.Context(), r, c, a, at, "gpt-5.4", "gpt-5.4")
			if result == nil {
				return nil, err
			}
			return wrap(result.usage, err)
		}},
		{"raw_chat_sse", false, true, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			return s.streamRawChatCompletions(c, r, a, "gpt-5.4", "gpt-5.4", "gpt-5.4", nil, nil, at, 0)
		}},
		{"compat_chat_sse", false, false, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			return s.handleChatStreamingResponse(r, c, a, "gpt-5.4", "gpt-5.4", "gpt-5.4", at, 0, nil, OpenAIResponsesImageBillingConfig{})
		}},
		{"compat_messages_sse", false, false, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			return s.handleAnthropicStreamingResponse(r, c, a, "gpt-5.4", "gpt-5.4", "gpt-5.4", at)
		}},
		{"compat_chat_buffered", false, false, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			return s.handleChatBufferedStreamingResponse(r, c, a, "gpt-5.4", "gpt-5.4", "gpt-5.4", at, nil, OpenAIResponsesImageBillingConfig{})
		}},
		{"compat_messages_buffered", false, false, func(s *OpenAIGatewayService, c *gin.Context, r *http.Response, a *Account, at time.Time) (*OpenAIForwardResult, error) {
			return s.handleAnthropicBufferedStreamingResponse(r, c, a, "gpt-5.4", "gpt-5.4", "gpt-5.4", at)
		}},
	}
}

func openAIHTTPCompletionPayload(raw, jsonBody, complete bool) string {
	if raw {
		if jsonBody {
			return `{"id":"chat","object":"chat.completion","model":"gpt-5.4","choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":20}}`
		}
		if complete {
			return "data: " + `{"id":"chat","model":"gpt-5.4","choices":[{"delta":{"content":"done"},"finish_reason":null}]}` + "\n\n" +
				"data: " + `{"id":"chat","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20}}` + "\n\ndata: [DONE]\n\n"
		}
		return "data: " + `{"id":"chat","model":"gpt-5.4","choices":[{"delta":{"content":"partial"},"finish_reason":null}],"usage":{"prompt_tokens":100,"completion_tokens":20}}` + "\n\n"
	}
	status := "in_progress"
	if complete {
		status = "completed"
	}
	response := fmt.Sprintf(`{"id":"resp_completion","object":"response","model":"gpt-5.4","status":%q,"output":[{"id":"msg","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":100,"output_tokens":20}}`, status)
	if jsonBody {
		return response
	}
	prefix := "data: " + `{"type":"response.created","response":{"id":"resp_completion","model":"gpt-5.4","status":"in_progress"}}` + "\n\n" +
		"data: " + `{"type":"response.output_text.delta","item_id":"msg","output_index":0,"content_index":0,"delta":"done"}` + "\n\n"
	return prefix + "data: " + fmt.Sprintf(`{"type":%q,"response":%s}`, "response."+status, response) + "\n\n"
}

func TestOpenAIHTTPUsageCompletionBeforeClientWrite(t *testing.T) {
	billing, _ := consumptionPriceFixture(t)
	for _, path := range openAIHTTPCompletionPaths() {
		for _, queued := range []bool{false, true} {
			for _, failWrite := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/queued=%t/write_failure=%t", path.name, queued, failWrite), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						s := newOpenAIImageGenerationControlTestService(nil)
						s.billingService = billing
						if queued {
							s.cfg.Gateway.StreamDataIntervalTimeout = 24 * 3600
						}
						c, _ := newOpenAIImageGenerationControlTestContext(true, "completion")
						writer := &openAICompletionSlowWriter{ResponseWriter: c.Writer, fail: failWrite}
						c.Writer = writer
						account := newOpenAIImageGenerationControlTestAccount()
						_, finish, err := s.captureOpenAIUsage(t.Context(), c, account)
						require.NoError(t, err)
						at := time.Now()
						contentType := "text/event-stream"
						if path.json {
							contentType = "application/json"
						}
						resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(openAIHTTPCompletionPayload(path.raw, path.json, true)))}
						result, _ := path.run(s, c, resp, account, at)
						require.NotNil(t, result)
						finish(result)
						require.Equal(t, at, result.UsageCompletedAt, "终态在原始读取时已到达，不能使用下游写完或队列消费时刻")
						require.False(t, result.UsageCompletionUnknown)
						require.False(t, writer.completed.IsZero(), "用例必须真实经过慢客户端写入")
						require.True(t, writer.completed.After(result.UsageCompletedAt))
						priceCtx := withUpstreamPriceContext(t.Context(), PlatformOpenAI, "/v1/responses", result.PriceCapturedAt, result.PriceSnapshot)
						entry := s.prepareOpenAIConsumption(priceCtx, result)
						require.Equal(t, "complete", entry.Status)
						require.Positive(t, entry.CostUSD)
					})
				})
			}
		}
	}
}

func TestOpenAIHTTPUsageCompletionMissingTerminalKeepsCost(t *testing.T) {
	billing, _ := consumptionPriceFixture(t)
	for _, path := range openAIHTTPCompletionPaths() {
		if path.raw && path.json {
			continue
		}
		t.Run(path.name, func(t *testing.T) {
			s := newOpenAIImageGenerationControlTestService(nil)
			s.billingService = billing
			c, _ := newOpenAIImageGenerationControlTestContext(true, "partial")
			account := newOpenAIImageGenerationControlTestAccount()
			_, finish, err := s.captureOpenAIUsage(t.Context(), c, account)
			require.NoError(t, err)
			contentType := "text/event-stream"
			if path.json {
				contentType = "application/json"
			}
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(openAIHTTPCompletionPayload(path.raw, path.json, false)))}
			result, _ := path.run(s, c, resp, account, time.Now())
			require.NotNil(t, result)
			finish(result)
			require.True(t, result.UsageCompletionUnknown)
			require.True(t, observedOpenAIUsageCompleted(c).IsZero())
			priceCtx := withUpstreamPriceContext(t.Context(), PlatformOpenAI, "/v1/responses", result.PriceCapturedAt, result.PriceSnapshot)
			entry := s.prepareOpenAIConsumption(priceCtx, result)
			require.Equal(t, "completion_time_unknown", entry.Status)
			require.Positive(t, entry.CostUSD, "完整终态缺失不能抹掉已经核实的用量金额")
		})
	}
}

func TestOpenAIHTTPUsageCompletionFailureTerminalAndCompatError(t *testing.T) {
	for _, terminal := range []string{"completed", "failed", "incomplete", "cancelled", "canceled"} {
		t.Run(terminal, func(t *testing.T) {
			s := newOpenAIImageGenerationControlTestService(nil)
			c, _ := newOpenAIImageGenerationControlTestContext(true, "terminal")
			payload := fmt.Sprintf("data: {\"type\":\"response.%s\",\"response\":{\"id\":\"resp_terminal\",\"model\":\"gpt-5.4\",\"status\":%q,\"usage\":{\"input_tokens\":100,\"output_tokens\":20}}}\n\n", terminal, terminal)
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(payload))}
			result, usage, _, _, err := s.readOpenAICompatBufferedTerminal(resp, c, newOpenAIImageGenerationControlTestAccount(), "completion", "terminal")
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, 100, usage.InputTokens)
			require.False(t, observedOpenAIUsageCompleted(c).IsZero())
		})
	}
	t.Run("错误响应在慢客户端之前读完", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newOpenAIImageGenerationControlTestService(nil)
			c, _ := newOpenAIImageGenerationControlTestContext(true, "error")
			writer := &openAICompletionSlowWriter{ResponseWriter: c.Writer}
			c.Writer = writer
			at := time.Now()
			resp := &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"invalid input"},"usage":{"input_tokens":100,"output_tokens":20}}`))}
			result, err := s.handleCompatErrorResponse(resp, c, newOpenAIImageGenerationControlTestAccount(), writeChatCompletionsError, "gpt-5.4")
			require.Error(t, err)
			require.NotNil(t, result)
			require.Equal(t, at, result.UsageCompletedAt)
			require.False(t, result.UsageCompletionUnknown)
			require.True(t, writer.completed.After(at))
		})
	})
}

func TestOpenAIHTTPUsageCompletionMalformedTerminalStaysUnknown(t *testing.T) {
	for _, path := range openAIHTTPCompletionPaths() {
		if path.name != "responses_sse" && path.name != "passthrough_sse" {
			continue
		}
		t.Run(path.name, func(t *testing.T) {
			s := newOpenAIImageGenerationControlTestService(nil)
			c, _ := newOpenAIImageGenerationControlTestContext(true, "truncated-terminal")
			body := openAIHTTPCompletionPayload(false, false, false) + "data: {\"type\":\"response.completed\",\"response\":\n\n"
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
			result, _ := path.run(s, c, resp, newOpenAIImageGenerationControlTestAccount(), time.Now())
			require.NotNil(t, result)
			require.Equal(t, 100, result.Usage.InputTokens)
			require.True(t, observedOpenAIUsageCompleted(c).IsZero(), "截断 JSON 中的 type 字段不能证明完整终态已到达")
		})
	}
}

func TestOpenAIHTTPUsageCompletionForwardCapture(t *testing.T) {
	billing, _ := consumptionPriceFixture(t)
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprintf("passthrough=%t", passthrough), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &httpUpstreamRecorder{onRequest: func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(openAIHTTPCompletionPayload(false, true, true)))}, nil
				}}
				s := newOpenAIImageGenerationControlTestService(upstream)
				s.billingService = billing
				c, _ := newOpenAIImageGenerationControlTestContext(true, "public-forward")
				writer := &openAICompletionSlowWriter{ResponseWriter: c.Writer}
				c.Writer = writer
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_passthrough": passthrough}
				at := time.Now()
				result, err := s.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`))
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, at, result.UsageCompletedAt)
				require.False(t, result.UsageCompletionUnknown)
				require.NotNil(t, result.PriceSnapshot)
				require.True(t, writer.completed.After(result.UsageCompletedAt))
			})
		})
	}
}

func TestOpenAIHTTPUsageCompletionBufferedSSETailKeepsTerminalTime(t *testing.T) {
	for _, path := range openAIHTTPCompletionPaths() {
		if !path.json || path.raw {
			continue
		}
		for _, contentType := range []string{"text/event-stream", "application/json"} {
			t.Run(path.name+"/"+contentType, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := newOpenAIImageGenerationControlTestService(nil)
					c, _ := newOpenAIImageGenerationControlTestContext(true, "buffered-tail")
					writer := &openAICompletionSlowWriter{ResponseWriter: c.Writer}
					c.Writer = writer
					at := time.Now()
					body := io.MultiReader(strings.NewReader(openAIHTTPCompletionPayload(false, false, true)), &openAICompletionDelayedReader{Reader: strings.NewReader(": late keepalive\n\n")})
					resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(body)}
					result, err := path.run(s, c, resp, newOpenAIImageGenerationControlTestAccount(), at)
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Equal(t, at, observedOpenAIUsageCompleted(c), "完整终态之后的心跳不能推进计量截止时间")
					require.Equal(t, at.Add(3*time.Hour), writer.completed)
				})
			})
		}
	}
}
