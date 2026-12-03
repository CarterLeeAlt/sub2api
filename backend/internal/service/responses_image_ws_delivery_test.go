package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const wsDeliveryImageOne = `{"type":"image_generation_call","id":"img_one","status":"completed","result":"first-image","size":"1024x1024"}`
const wsDeliveryImageTwo = `{"type":"image_generation_call","status":"completed","result":"second-image","size":"1536x1024"}`

func wsDeliveryEvents() [][]byte {
	return [][]byte{
		[]byte(`{"type":"response.output_item.done","item":` + wsDeliveryImageOne + `}`),
		[]byte(`{"type":"response.output_item.done","item":` + wsDeliveryImageOne + `}`),
		[]byte(`{"type":"response.output_item.done","item":` + wsDeliveryImageTwo + `}`),
		[]byte(`{"type":"response.completed","response":{"id":"resp_images","model":"gpt-5.4","output":[` + wsDeliveryImageOne + `,` + wsDeliveryImageTwo + `],"usage":{"input_tokens":13,"output_tokens":21,"output_tokens_details":{"image_tokens":17}}}}`),
	}
}

func wsDeliveryInterruptedEvents() [][]byte {
	return [][]byte{
		[]byte(`{"type":"response.created","response":{"id":"resp_interrupted","usage":{"input_tokens":13,"output_tokens":21,"output_tokens_details":{"image_tokens":17}}}}`),
		[]byte(`{"type":"response.output_text.delta","delta":"drawing"}`),
		[]byte(`{"type":"response.output_item.done","item":` + wsDeliveryImageOne + `}`),
	}
}

func wsDeliveryPartialOnlyEvents() [][]byte {
	return [][]byte{
		[]byte(`{"type":"response.image_generation_call.partial_image","item_id":"img_one","partial_image_index":0,"partial_image_b64":"unfinished-image"}`),
		[]byte(`{"type":"response.completed","response":{"id":"resp_partial","output":[],"usage":{"input_tokens":13,"output_tokens":21,"output_tokens_details":{"image_tokens":17}}}}`),
	}
}

func wsDeliveryFailedEvents() [][]byte {
	events := wsDeliveryEvents()
	events[len(events)-1] = bytes.Replace(events[len(events)-1], []byte("response.completed"), []byte("response.failed"), 1)
	return events
}

type wsDeliveryHTTPWriter struct {
	header     http.Header
	body       bytes.Buffer
	writes     int
	flushes    int
	failWrite  int
	failFlush  int
	shortWrite bool
}

func (w *wsDeliveryHTTPWriter) Header() http.Header { return w.header }
func (w *wsDeliveryHTTPWriter) WriteHeader(int)     {}
func (w *wsDeliveryHTTPWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failWrite {
		if w.shortWrite {
			return len(p) / 2, nil
		}
		return 0, io.ErrClosedPipe
	}
	return w.body.Write(p)
}
func (w *wsDeliveryHTTPWriter) Flush() { _ = w.FlushError() }
func (w *wsDeliveryHTTPWriter) FlushError() error {
	w.flushes++
	if w.flushes == w.failFlush {
		return io.ErrClosedPipe
	}
	return nil
}

func newWSImageDeliveryService(t *testing.T, events [][]byte) (*OpenAIGatewayService, *Account) {
	t.Helper()
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeCtxPool
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
	cfg.Gateway.OpenAIWS.QueueLimitPerConn = 8
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.EventFlushBatchSize = 1
	conn := &openAIWSCaptureConn{events: events}
	pool := newOpenAIWSConnPool(cfg)
	dialer := &openAIWSCaptureDialer{conn: conn}
	pool.setClientDialerForTest(dialer)
	t.Cleanup(pool.Close)
	svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: &httpUpstreamRecorder{}, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(), openaiWSPool: pool, openaiWSPassthroughDialer: dialer}
	account := &Account{ID: 8901, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"api_key": "sk-test"}, Extra: map[string]any{"openai_apikey_responses_websockets_v2_mode": OpenAIWSIngressModeCtxPool}}
	return svc, account
}

func TestResponsesImageWSDeliveryHTTPIngress(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{true, false} {
		for _, tc := range []struct {
			name                       string
			failWrite, failFlush, want int
			short                      bool
			events                     [][]byte
		}{
			{name: "success_deduplicates", want: 2},
			{name: "first_write_fails", failWrite: 1},
			{name: "short_write", failWrite: 1, short: true},
			{name: "first_flush_fails", failFlush: 1},
			{name: "later_flush_fails", failFlush: 3, want: 1},
			{name: "partial_delivery", failWrite: 3, want: 1},
			{name: "interrupted_after_image", want: 1, events: wsDeliveryInterruptedEvents()},
			{name: "partial_only", events: wsDeliveryPartialOnlyEvents()},
			{name: "only_terminal", want: 2, events: wsDeliveryEvents()[3:]},
			{name: "failed_terminal", want: 2, events: wsDeliveryFailedEvents()},
		} {
			t.Run(fmt.Sprintf("stream_%v/%s", stream, tc.name), func(t *testing.T) {
				if !stream && (tc.name == "partial_delivery" || tc.name == "later_flush_fails") {
					t.Skip("one JSON response has one delivery boundary")
				}
				events := tc.events
				if events == nil {
					events = wsDeliveryEvents()
				}
				want := tc.want
				if !stream && tc.name == "interrupted_after_image" {
					want = 0
				}
				svc, account := newWSImageDeliveryService(t, events)
				writer := &wsDeliveryHTTPWriter{header: make(http.Header), failWrite: tc.failWrite, failFlush: tc.failFlush, shortWrite: tc.short}
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				c.Set("api_key", &APIKey{Group: &Group{AllowImageGeneration: true}})
				result, err := svc.Forward(context.Background(), c, account, []byte(fmt.Sprintf(`{"model":"gpt-5.4","stream":%v,"input":"draw","tools":[{"type":"image_generation","model":"gpt-image-2"}]}`, stream)))
				if tc.name == "interrupted_after_image" || (!stream && (tc.failWrite > 0 || tc.failFlush > 0)) {
					require.Error(t, err)
				}
				dialer, ok := svc.openaiWSPassthroughDialer.(*openAIWSCaptureDialer)
				require.True(t, ok, "the fixture must retain its capture dialer")
				require.Equal(t, 1, dialer.DialCount(), "retained usage must stop reconnect retries")
				require.NotNil(t, result)
				require.Equal(t, tc.name != "partial_only", result.ImageOutputObserved)
				if result.ImageOutputObserved {
					require.Equal(t, "gpt-image-2", result.BillingModel)
				}
				require.Equal(t, want, result.ImageCount)
				require.Len(t, result.ImageOutputSizes, want)
				require.Equal(t, 13, result.Usage.InputTokens)
				require.Equal(t, 21, result.Usage.OutputTokens)
				require.Equal(t, 17, result.Usage.ImageOutputTokens)
			})
		}
	}
}

func TestResponsesImageWSDeliveryHTTPBridge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name         string
		failAt, want int
		writeErr     error
		events       [][]byte
	}{
		{name: "success_deduplicates", want: 2},
		{name: "first_write_fails", failAt: 1, writeErr: io.ErrClosedPipe},
		{name: "partial_delivery", failAt: 3, want: 1, writeErr: io.ErrClosedPipe},
		{name: "unknown_write_error", failAt: 3, want: 1, writeErr: errors.New("transport write failed")},
		{name: "interrupted_after_image", want: 1, events: wsDeliveryInterruptedEvents()},
		{name: "partial_only", events: wsDeliveryPartialOnlyEvents()},
		{name: "only_terminal", want: 2, events: wsDeliveryEvents()[3:]},
		{name: "failed_terminal", want: 2, events: wsDeliveryFailedEvents()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, account := newWSImageDeliveryService(t, nil)
			var body strings.Builder
			events := tc.events
			if events == nil {
				events = wsDeliveryEvents()
			}
			for _, event := range events {
				fmt.Fprintf(&body, "data: %s\n\n", event)
			}
			svc.httpUpstream = &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body.String()))}}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			writes := 0
			result, _ := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, account, "test-token", []byte(`{"type":"response.create","model":"gpt-5.4","input":"draw"}`), 0, "gpt-5.4", "gpt-image-2", "1K", "", "", 1, nil, func([]byte) error {
				writes++
				if writes == tc.failAt {
					return tc.writeErr
				}
				return nil
			})
			require.NotNil(t, result)
			require.Equal(t, tc.name != "partial_only", result.ImageOutputObserved)
			require.Equal(t, tc.want, result.ImageCount)
			require.Len(t, result.ImageOutputSizes, tc.want)
			require.Equal(t, 13, result.Usage.InputTokens)
			require.Equal(t, 21, result.Usage.OutputTokens)
			require.Equal(t, 17, result.Usage.ImageOutputTokens)
		})
	}
}

type wsImageDeliveryGatedConn struct {
	*openAIWSCaptureConn
	ack               <-chan struct{}
	closeClient       func()
	readCount, failAt int
}

func (c *wsImageDeliveryGatedConn) ReadMessage(ctx context.Context) ([]byte, error) {
	c.readCount++
	if c.readCount > 1 && (c.failAt == 0 || c.readCount <= c.failAt) {
		select {
		case <-c.ack:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if c.readCount == c.failAt {
		c.closeClient()
	}
	return c.openAIWSCaptureConn.ReadMessage(ctx)
}

func (c *wsImageDeliveryGatedConn) ReadFrame(ctx context.Context) (coderws.MessageType, []byte, error) {
	payload, err := c.ReadMessage(ctx)
	return coderws.MessageText, payload, err
}

func TestResponsesImageWSDeliveryClientIngress(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		for _, tc := range []struct {
			name         string
			failAt, want int
			events       [][]byte
		}{
			{name: "success_deduplicates", want: 2},
			{name: "first_write_fails", failAt: 1},
			{name: "partial_delivery", failAt: 3, want: 1},
			{name: "terminal_write_fails", failAt: 4, want: 2},
			{name: "interrupted_after_image", want: 1, events: wsDeliveryInterruptedEvents()},
			{name: "partial_only", events: wsDeliveryPartialOnlyEvents()},
			{name: "only_terminal", want: 2, events: wsDeliveryEvents()[3:]},
			{name: "failed_terminal", want: 2, events: wsDeliveryFailedEvents()},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				svc, account := newWSImageDeliveryService(t, nil)
				account.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
				acks := make(chan struct{}, 8)
				resultCh := make(chan *OpenAIForwardResult, 4)
				done := make(chan error, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := coderws.Accept(w, r, nil)
					if err != nil {
						done <- err
						return
					}
					defer func() { _ = conn.CloseNow() }()
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_, payload, err := conn.Read(ctx)
					if err != nil {
						done <- err
						return
					}
					events := tc.events
					if events == nil {
						events = wsDeliveryEvents()
					}
					upstream := &wsImageDeliveryGatedConn{openAIWSCaptureConn: &openAIWSCaptureConn{events: events}, ack: acks, failAt: tc.failAt, closeClient: func() { _ = conn.CloseNow() }}
					dialer := &openAIWSClientConnCancelDialer{conn: upstream}
					svc.openaiWSPool.setClientDialerForTest(dialer)
					svc.openaiWSPassthroughDialer = dialer
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = r.Clone(ctx)
					c.Set("api_key", &APIKey{Group: &Group{AllowImageGeneration: true}})
					done <- svc.ProxyResponsesWebSocketFromClient(ctx, c, conn, account, "sk-test", payload, &OpenAIWSIngressHooks{AfterTurn: func(_ int, result *OpenAIForwardResult, _ error) {
						if result != nil {
							resultCh <- result
						}
					}})
				}))
				defer server.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
				require.NoError(t, err)
				defer func() { _ = client.CloseNow() }()
				require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.4","tools":[{"type":"image_generation","model":"gpt-image-2","size":"1024x1024"}],"input":"draw"}`)))
				for {
					_, payload, err := client.Read(ctx)
					if err != nil {
						break
					}
					acks <- struct{}{}
					if bytes.Contains(payload, []byte(`"response.completed"`)) || bytes.Contains(payload, []byte(`"response.failed"`)) {
						_ = client.CloseNow()
						break
					}
				}
				select {
				case proxyErr := <-done:
					switch {
					case tc.name == "interrupted_after_image":
						require.Error(t, proxyErr)
						if mode == OpenAIWSIngressModeCtxPool {
							require.ErrorIs(t, proxyErr, io.EOF)
						} else {
							require.ErrorContains(t, proxyErr, "before terminal event")
						}
					case mode == OpenAIWSIngressModePassthrough && tc.failAt > 0:
						// After any delivered frame, the concurrent client reader may
						// observe closure before the writer and finish the drain cleanly.
						if tc.failAt == 1 {
							require.Error(t, proxyErr)
						}
						if proxyErr != nil {
							require.True(t, isOpenAIWSClientDisconnectError(proxyErr), "unexpected proxy failure: %v", proxyErr)
						}
					default:
						require.NoError(t, proxyErr)
					}
				case <-ctx.Done():
					t.Fatal("proxy did not finish")
				}
				select {
				case result := <-resultCh:
					require.Equal(t, tc.name != "partial_only", result.ImageOutputObserved)
					if result.ImageOutputObserved {
						require.Equal(t, "gpt-image-2", result.BillingModel)
					}
					require.Equal(t, tc.want, result.ImageCount)
					require.Len(t, result.ImageOutputSizes, tc.want)
					require.Equal(t, 13, result.Usage.InputTokens)
					require.Equal(t, 21, result.Usage.OutputTokens)
					require.Equal(t, 17, result.Usage.ImageOutputTokens)
					require.Empty(t, resultCh, "each turn must be settled only once")
				default:
					t.Fatal("turn usage was not reported")
				}
			})
		}
	}
}

func TestResponsesImageWSDeliveryNonStreamOnlyCountsFinalBody(t *testing.T) {
	svc, account := newWSImageDeliveryService(t, [][]byte{
		[]byte(`{"type":"response.output_item.done","item":` + wsDeliveryImageOne + `}`),
		[]byte(`{"type":"response.completed","response":{"id":"resp_without_image","output":[],"usage":{"input_tokens":13,"output_tokens":21}}}`),
	})
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set("api_key", &APIKey{Group: &Group{AllowImageGeneration: true}})
	result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.4","stream":false,"input":"draw","tools":[{"type":"image_generation","model":"gpt-image-2"}]}`))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.ImageOutputObserved)
	require.Zero(t, result.ImageCount)
	require.Empty(t, result.ImageOutputSizes)
	require.Equal(t, 13, result.Usage.InputTokens)
	require.Equal(t, 21, result.Usage.OutputTokens)
}
