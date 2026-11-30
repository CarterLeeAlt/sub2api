package service

import (
	"context"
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

// The billed turn result of a WS passthrough image generation must carry the
// image input tokens and the tool_usage.image_gen backfill, as HTTP does.
func TestOpenAIWSPassthroughTurnResultCarriesImageUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cfg := &config.Config{}
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	cfg.Gateway.OpenAIWS.IngressModeDefault = OpenAIWSIngressModeCtxPool
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3

	upstreamConn := &openAIWSCaptureConn{
		events: [][]byte{
			[]byte(`{"type":"response.completed","response":{"id":"resp_ws_image","model":"gpt-5.4","output":[{"id":"ig_ws_1","type":"image_generation_call","status":"completed","result":"final-image"}],"usage":{"input_tokens":120,"output_tokens":70,"input_tokens_details":{"image_tokens":40,"cache_write_tokens":20,"cache_write_tokens_details":{"ttl_30m_tokens":5,"ttl_12h_tokens":15}}},"tool_usage":{"image_gen":{"input_tokens":1000,"input_tokens_details":{"image_tokens":900,"text_tokens":100},"output_tokens":55,"output_tokens_details":{"image_tokens":55,"text_tokens":0}}}}}`),
		},
	}
	svc := &OpenAIGatewayService{
		cfg:                       cfg,
		httpUpstream:              &httpUpstreamRecorder{},
		cache:                     &stubGatewayCache{},
		openaiWSResolver:          NewOpenAIWSProtocolResolver(cfg),
		toolCorrector:             NewCodexToolCorrector(),
		openaiWSPassthroughDialer: &openAIWSCaptureDialer{conn: upstreamConn},
	}
	account := &Account{
		ID: 453, Name: "openai-ws-image-usage", Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test"},
		Extra:       map[string]any{"openai_apikey_responses_websockets_v2_mode": OpenAIWSIngressModePassthrough},
	}

	resultCh := make(chan *OpenAIForwardResult, 1)
	hooks := &OpenAIWSIngressHooks{
		AfterTurn: func(_ int, result *OpenAIForwardResult, turnErr error) {
			if turnErr == nil && result != nil {
				resultCh <- result
			}
		},
	}
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ginCtx.Request = r.Clone(r.Context())
		readCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		_, firstMessage, readErr := conn.Read(readCtx)
		cancel()
		if readErr != nil {
			return
		}
		_ = svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, account, "sk-test", firstMessage, hooks)
	}))
	defer wsServer.Close()

	dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
	clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
	cancelDial()
	require.NoError(t, err)
	defer func() { _ = clientConn.CloseNow() }()

	writeCtx, cancelWrite := context.WithTimeout(context.Background(), 3*time.Second)
	require.NoError(t, clientConn.Write(writeCtx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.4","tools":[{"type":"image_generation","model":"gpt-image-2"}],"input":"draw"}`)))
	cancelWrite()
	readCtx, cancelRead := context.WithTimeout(context.Background(), 3*time.Second)
	_, _, readErr := clientConn.Read(readCtx)
	cancelRead()
	require.NoError(t, readErr)
	_ = clientConn.Close(coderws.StatusNormalClosure, "done")

	select {
	case result := <-resultCh:
		require.Equal(t, 120, result.Usage.InputTokens)
		require.Equal(t, 20, result.Usage.CacheCreationInputTokens)
		require.Equal(t, 5, result.Usage.CacheCreation30mInputTokens)
		require.Equal(t, 15, result.Usage.CacheCreation12hInputTokens)
		require.Equal(t, 40, result.Usage.ImageInputTokens, "usage image input wins over the hosted tool breakdown")
		require.Zero(t, result.Usage.ImageOutputTokens)
		require.NotNil(t, result.Usage.ImageTool)
		require.Equal(t, 55, result.Usage.ImageTool.ImageOutputTokens, "tool usage retains its independent attribution")
		require.Equal(t, "missing", result.Usage.ImageTool.Fields["cached_tokens"])
		require.Equal(t, "gpt-image-2", result.ImageToolModel)
		price := NewBillingService(cfg, nil)
		entry := (&OpenAIGatewayService{billingService: price}).prepareOpenAIConsumption(withUpstreamPriceContext(t.Context(), PlatformOpenAI, "/v1/responses", time.Now(), price.OpenAIPriceSnapshot()), result)
		require.NotNil(t, entry)
		require.InDelta(t, 100*5.0/1e6+900*8.0/1e6+55*30.0/1e6, entry.Parts[1].CostUSD, 1e-8)
		require.Equal(t, "complete", entry.Parts[1].Status)
	case <-time.After(5 * time.Second):
		t.Fatal("passthrough turn result was not reported")
	}
}
