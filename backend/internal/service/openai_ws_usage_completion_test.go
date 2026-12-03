package service

import (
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
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestWSHTTPBridgeUsageCompletionBeforeDownstream(t *testing.T) {
	for _, event := range []string{"response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled", "error", "response.created"} {
		for _, failWrite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%t", event, failWrite), func(t *testing.T) {
				payload := fmt.Sprintf("data: {\"type\":%q,\"response\":{\"id\":\"resp_completion\",\"created_at\":1,\"usage\":{\"input_tokens\":13,\"output_tokens\":21}},\"error\":{\"type\":\"invalid_request_error\",\"message\":\"invalid input\"}}\n\n", event)
				upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(payload))}}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
				account := &Account{ID: 5883, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1}
				body := []byte(`{"type":"response.create","model":"gpt-5.5","stream":true,"input":"hi"}`)
				var writeStarted time.Time
				result, _ := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, account, "test-token", body, len(body), "gpt-5.5", "", "", "", "", 2, nil, func([]byte) error {
					if writeStarted.IsZero() {
						writeStarted = time.Now()
					}
					time.Sleep(3 * time.Millisecond)
					if failWrite {
						return io.ErrClosedPipe
					}
					return nil
				})
				require.NotNil(t, result)
				require.Equal(t, 13, result.Usage.InputTokens)
				if event == "response.created" {
					require.True(t, result.UsageCompletedAt.IsZero())
					require.True(t, result.UsageCompletionUnknown)
					return
				}
				require.False(t, writeStarted.IsZero())
				require.False(t, result.UsageCompletedAt.IsZero())
				require.False(t, result.UsageCompletedAt.After(writeStarted))
				require.False(t, result.UsageCompletionUnknown)
			})
		}
	}
}

func TestWSV2UsageCompletionBeforeDownstream(t *testing.T) {
	for _, event := range []string{"response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled", "response.created"} {
		for _, failWrite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%t", event, failWrite), func(t *testing.T) {
				cfg := newOpenAIWSExecutionScopeTestConfig()
				payload := []byte(fmt.Sprintf(`{"type":%q,"response":{"id":"resp_completed","model":"gpt-5.5","created_at":1,"usage":{"input_tokens":13,"output_tokens":21}}}`, event))
				upstream := &openAIWSCaptureConn{events: [][]byte{payload}}
				if event == "response.created" {
					upstream.events = append(upstream.events, []byte(`{"type":"response.output_text.delta","delta":"partial"}`))
				}
				pool := newOpenAIWSConnPool(cfg)
				pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: upstream})
				defer pool.Close()
				svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: &httpUpstreamRecorder{}, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(), openaiWSPool: pool}
				writer := &usageCompletionWriter{ResponseRecorder: httptest.NewRecorder(), fail: failWrite}
				var firstWrite time.Time
				writer.beforeWrite = func() {
					if firstWrite.IsZero() {
						firstWrite = time.Now()
					}
				}
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				account := &Account{ID: 5885, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"api_key": "sk-test"}, Extra: map[string]any{"responses_websockets_v2_enabled": true}}
				result, _ := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.5","stream":true,"input":"hi"}`))
				require.NotNil(t, result)
				require.Equal(t, 13, result.Usage.InputTokens)
				require.Equal(t, 21, result.Usage.OutputTokens)
				if event == "response.created" {
					require.True(t, result.UsageCompletionUnknown)
					return
				}
				require.False(t, firstWrite.IsZero())
				require.False(t, result.UsageCompletedAt.IsZero())
				require.False(t, result.UsageCompletedAt.After(firstWrite))
				require.False(t, result.UsageCompletionUnknown)
			})
		}
	}
}

func TestWSIngressUsageCompletionReachesAfterTurn(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprintf("passthrough=%t", passthrough), func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(context.Canceled)
			upstream := newStagedPassthroughConn()
			cfg := passthroughLifecycleConfig()
			svc := newPassthroughLifecycleService(cfg, upstream)
			account := passthroughLifecycleAccount()
			if !passthrough {
				account.Extra["openai_apikey_responses_websockets_v2_mode"] = OpenAIWSIngressModeCtxPool
				pool := newOpenAIWSConnPool(cfg)
				pool.setClientDialerForTest(&stagedPassthroughDialer{conn: upstream})
				svc.openaiWSPool = pool
				defer pool.Close()
			}
			completed := make(chan *OpenAIForwardResult, 1)
			hooks := &OpenAIWSIngressHooks{AfterTurn: func(_ int, result *OpenAIForwardResult, _ error) { completed <- result }}
			server, serverErr := startPassthroughHookRecordingServer(t, ctx, svc, account, hooks)
			defer server.Close()
			client := dialPassthroughLifecycleClient(t, server)
			defer func() { _ = client.CloseNow() }()
			upstream.Send(`{"type":"response.completed","response":{"id":"resp_completion","usage":{"input_tokens":13,"output_tokens":21}}}`)
			_, err := readPassthroughLifecycleFrame(t, client, 3*time.Second)
			require.NoError(t, err)
			clientReceivedAt := time.Now()
			select {
			case result := <-completed:
				require.NotNil(t, result)
				require.Equal(t, 13, result.Usage.InputTokens)
				require.False(t, result.UsageCompletedAt.IsZero())
				require.False(t, result.UsageCompletedAt.After(clientReceivedAt))
				require.False(t, result.UsageCompletionUnknown)
			case <-time.After(3 * time.Second):
				t.Fatal("missing AfterTurn")
			}
			_ = client.CloseNow()
			cancel(context.Canceled)
			select {
			case err := <-serverErr:
				if err != nil {
					require.True(t, errors.Is(err, context.Canceled) || isOpenAIWSClientDisconnectError(err), "%v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("ingress did not stop")
			}
		})
	}
}

func TestWSHTTPBridgeUsageCompletionKeepsBufferedReceiveTime(t *testing.T) {
	// Both events are read by bufio at once. The terminal must keep that read's
	// time even though delivery of the preceding delta is slow.
	payload := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":13,\"output_tokens\":21}}}\n\n"
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	body := []byte(`{"type":"response.create","model":"gpt-5.5","stream":true,"input":"hi"}`)
	var firstWrite time.Time
	result, err := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, &Account{ID: 5884, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "test-token", body, len(body), "gpt-5.5", "", "", "", "", 2, nil, func([]byte) error {
		if firstWrite.IsZero() {
			firstWrite = time.Now()
		}
		time.Sleep(5 * time.Millisecond)
		return nil
	})
	require.NoError(t, err)
	require.False(t, result.UsageCompletedAt.IsZero())
	require.False(t, result.UsageCompletedAt.After(firstWrite))
}
