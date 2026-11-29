//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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

const responsesDeliveryImageJSON = `{"id":"resp_image","object":"response","status":"completed","output":[{"id":"img_1","type":"image_generation_call","result":"image-one"}],"usage":{"input_tokens":4,"output_tokens":8}}`

type responsesDeliveryListener struct {
	conn     net.Conn
	accepted bool
	done     chan struct{}
	once     sync.Once
}

func (l *responsesDeliveryListener) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l.conn, nil
	}
	<-l.done
	return nil, net.ErrClosed
}
func (l *responsesDeliveryListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *responsesDeliveryListener) Addr() net.Addr { return l.conn.LocalAddr() }

func TestResponsesImageDeliveryRealHTTPBufferCannotConfirmClosedConnection(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()
	listener := &responsesDeliveryListener{conn: serverConn, done: make(chan struct{})}
	ready, disconnected := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(disconnected) }) }
	defer release()
	type observation struct {
		result   *openaiNonStreamingResult
		writeErr error
	}
	results := make(chan observation, 1)
	server := &http.Server{ReadHeaderTimeout: 3 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(ready)
		<-disconnected
		c, _ := gin.CreateTestContext(w)
		c.Request = r
		svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
		upstream := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(responsesDeliveryImageJSON))}
		result, _ := svc.handleNonStreamingResponse(context.Background(), upstream, c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "gpt-5", "gpt-5")
		results <- observation{result: result, writeErr: c.Errors.Last()}
	})}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	defer func() { require.NoError(t, server.Close()); require.ErrorIs(t, <-serveDone, http.ErrServerClosed) }()
	_, err := clientConn.Write([]byte("POST /v1/responses HTTP/1.1\r\nHost: image.local\r\nContent-Length: 0\r\n\r\n"))
	require.NoError(t, err)
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP handler did not receive request")
	}
	require.NoError(t, clientConn.Close())
	release()
	select {
	case got := <-results:
		require.ErrorIs(t, got.writeErr, io.ErrClosedPipe)
		require.NotNil(t, got.result)
		require.Zero(t, got.result.imageCount)
		require.Equal(t, 4, got.result.usage.InputTokens)
		require.Equal(t, 8, got.result.usage.OutputTokens)
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP handler did not finish")
	}
}

func TestResponsesImageDeliveryRequiresSSEDispatchBoundary(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, hasEarlierCompleteImage := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/prior=%t", passthrough, hasEarlierCompleteImage), func(t *testing.T) {
				writer := &responsesImageDeliveryWriter{ResponseRecorder: httptest.NewRecorder()}
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				body := "data: {\"type\":\"response.completed\",\"response\":" + responsesDeliveryImageJSON + "}\n"
				want := 0
				if hasEarlierCompleteImage {
					body = "data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"img_prior\",\"type\":\"image_generation_call\",\"result\":\"earlier-image\"}}\n\n" + body
					want = 1
				}
				upstream := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
				account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
				if passthrough {
					result, err := svc.handleStreamingResponsePassthrough(t.Context(), upstream, c, account, time.Now(), "gpt-5", "gpt-5")
					require.NoError(t, err)
					require.Equal(t, want, result.imageCount)
					require.Equal(t, 8, result.usage.OutputTokens)
				} else {
					result, err := svc.handleStreamingResponse(t.Context(), upstream, c, account, time.Now(), "gpt-5", "gpt-5")
					require.NoError(t, err)
					require.Equal(t, want, result.imageCount)
					require.Equal(t, 8, result.usage.OutputTokens)
				}
				require.False(t, strings.HasSuffix(writer.Body.String(), "\n\n"))
			})
		}
	}
}

func TestResponsesImageDeliveryFailedBufferedTurnRetainsTokenSettlement(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, code := range []string{"invalid_request_error", "server_error"} {
			t.Run(fmt.Sprintf("passthrough=%t/%s", passthrough, code), func(t *testing.T) {
				body := fmt.Sprintf("data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_failed\",\"status\":\"failed\",\"error\":{\"code\":%q,\"message\":\"generation failed\"},\"usage\":{\"input_tokens\":4,\"output_tokens\":8}}}\n\n", code)
				upstream := &httpUpstreamRecorder{onRequest: func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				}}
				svc := newOpenAIImageGenerationControlTestService(upstream)
				c, _ := newOpenAIImageGenerationControlTestContext(true, "failed-image-test")
				account := newOpenAIImageGenerationControlTestAccount()
				account.Extra = map[string]any{"openai_passthrough": passthrough}
				result, err := svc.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.4","input":"draw","tools":[{"type":"image_generation"}],"stream":false}`))
				require.Error(t, err)
				var retry *UpstreamFailoverError
				require.False(t, errors.As(err, &retry))
				require.NotNil(t, result)
				require.Zero(t, result.ImageCount)
				require.Equal(t, 4, result.Usage.InputTokens)
				require.Equal(t, 8, result.Usage.OutputTokens)
			})
		}
	}
}
