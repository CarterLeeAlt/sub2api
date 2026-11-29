package service

import (
	"context"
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

type usageCompletionWriter struct {
	*httptest.ResponseRecorder
	beforeWrite func()
	fail        bool
}

func (w *usageCompletionWriter) Write(data []byte) (int, error) {
	if w.beforeWrite != nil {
		w.beforeWrite()
	}
	time.Sleep(3 * time.Millisecond)
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(data)
}

func (w *usageCompletionWriter) WriteString(data string) (int, error) { return w.Write([]byte(data)) }

func TestImagesUsageCompletionBeforeDownstream(t *testing.T) {
	jsonBody := `{"created":1,"data":[{"b64_json":"aW1hZ2U="}],"usage":{"input_tokens":13,"output_tokens":21}}`
	nativeSSE := "data: " + `{"type":"image_generation.completed","created_at":1,"b64_json":"aW1hZ2U=","usage":{"input_tokens":13,"output_tokens":21}}` + "\n\n"
	oauthSSE := "data: " + `{"type":"response.completed","response":{"created_at":1,"output":[{"type":"image_generation_call","status":"completed","result":"aW1hZ2U="}],"usage":{"input_tokens":13,"output_tokens":21}}}` + "\n\n"
	for _, route := range []string{"native_json", "direct_json", "oauth_nonstream", "native_sse", "direct_sse", "oauth_sse"} {
		queues := []bool{false}
		if strings.HasSuffix(route, "_sse") {
			queues = append(queues, true)
		}
		for _, queued := range queues {
			for _, captured := range []bool{false, true} {
				for _, failWrite := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/queue=%t/capture=%t/fail=%t", route, queued, captured, failWrite), func(t *testing.T) {
						payload, contentType := jsonBody, "application/json"
						if route == "native_sse" || route == "direct_sse" {
							payload, contentType = nativeSSE, "text/event-stream"
						}
						if strings.HasPrefix(route, "oauth_") {
							payload, contentType = oauthSSE, "text/event-stream"
						}
						c, recorder, resp, session, _, _ := mediaCaptureContext(t, payload, contentType)
						defer session.Finish(time.Now(), "completed")
						if !captured {
							resp.Body = io.NopCloser(strings.NewReader(payload))
						}
						writer := &usageCompletionWriter{ResponseRecorder: recorder, fail: failWrite}
						request := c.Request
						c, _ = gin.CreateTestContext(writer)
						c.Request = request
						var atWrite time.Time
						writes := 0
						writer.beforeWrite = func() {
							writes++
							atWrite = observedOpenAIUsageCompleted(c)
							require.False(t, atWrite.IsZero(), "terminal must be marked before the first downstream byte")
							require.False(t, atWrite.After(time.Now()))
						}
						cfg := &config.Config{}
						if queued {
							cfg.Gateway.ImageStreamKeepaliveInterval = 60
						}
						svc := &OpenAIGatewayService{cfg: cfg}
						parsed := &OpenAIImagesRequest{ResponseFormat: "b64_json"}
						var usage OpenAIUsage
						switch route {
						case "native_json":
							usage, _, _, _ = svc.handleOpenAIImagesNonStreamingResponse(context.Background(), resp, c, &Account{}, parsed)
						case "direct_json":
							usage, _, _, _ = svc.handleCodexDirectImagesNonStreamingResponse(resp, c, parsed)
						case "oauth_nonstream":
							usage, _, _, _ = svc.handleOpenAIImagesOAuthNonStreamingResponse(resp, c, "b64_json", "gpt-image-2")
						case "native_sse":
							usage, _, _, _, _ = svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), nil)
						case "direct_sse":
							usage, _, _, _, _ = svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), parsed)
						case "oauth_sse":
							usage, _, _, _, _ = svc.handleOpenAIImagesOAuthStreamingResponse(resp, c, time.Now(), "b64_json", "image_generation", "gpt-image-2")
						}
						require.Positive(t, writes)
						require.Equal(t, atWrite, observedOpenAIUsageCompleted(c))
						require.Equal(t, 13, usage.InputTokens)
						require.Equal(t, 21, usage.OutputTokens)
					})
				}
			}
		}
	}
}

func TestImagesUsageCompletionTerminalAndPartial(t *testing.T) {
	for _, event := range []string{"response.failed", "response.incomplete", "response.cancelled", "response.canceled", "response.output_item.done"} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", event, streaming), func(t *testing.T) {
				payload := fmt.Sprintf("data: {\"type\":%q,\"response\":{\"usage\":{\"input_tokens\":13,\"output_tokens\":21}}}\n\n", event)
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
				resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}
				svc := &OpenAIGatewayService{cfg: &config.Config{}}
				var usage OpenAIUsage
				if streaming {
					usage, _, _, _, _ = svc.handleOpenAIImagesOAuthStreamingResponse(resp, c, time.Now(), "b64_json", "image_generation", "gpt-image-2")
				} else {
					usage, _, _, _ = svc.handleOpenAIImagesOAuthNonStreamingResponse(resp, c, "b64_json", "gpt-image-2")
				}
				require.Equal(t, event == "response.output_item.done", observedOpenAIUsageCompleted(c).IsZero())
				require.Equal(t, 13, usage.InputTokens)
				require.Equal(t, 21, usage.OutputTokens)
			})
		}
	}
}

func TestImagesUsageCompletionBeforeBackfill(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	var beforeDownload time.Time
	upstream := &httpUpstreamRecorder{onRequest: func(*http.Request) (*http.Response, error) {
		beforeDownload = observedOpenAIUsageCompleted(c)
		require.False(t, beforeDownload.IsZero())
		time.Sleep(5 * time.Millisecond)
		return b64BackfillImageResponse(200, "image/png", b64BackfillPNGBytes), nil
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	resp := b64BackfillImageResponse(200, "application/json", []byte(`{"data":[{"url":"https://cdn.example.com/image.png"}],"usage":{"input_tokens":13,"output_tokens":21}}`))
	usage, count, _, err := svc.handleOpenAIImagesNonStreamingResponse(context.Background(), resp, c, b64BackfillAccount(true), &OpenAIImagesRequest{ResponseFormat: "b64_json"})
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, 1, count)
	require.Equal(t, 13, usage.InputTokens)
	require.Equal(t, beforeDownload, observedOpenAIUsageCompleted(c))
}

type usageCompletionChunkReader struct {
	chunks     []string
	beforeRead func(int)
	reads      int
}

func (r *usageCompletionChunkReader) Read(p []byte) (int, error) {
	if r.beforeRead != nil {
		r.beforeRead(r.reads)
	}
	r.reads++
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.chunks[0])
	r.chunks[0] = r.chunks[0][n:]
	if r.chunks[0] == "" {
		r.chunks = r.chunks[1:]
	}
	return n, nil
}

func TestImagesUsageCompletionNonstreamBeforeTrailingRead(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	payload := "data: " + `{"type":"response.completed","response":{"output":[{"type":"image_generation_call","status":"completed","result":"aW1hZ2U="}],"usage":{"input_tokens":13,"output_tokens":21}}}` + "\n\n"
	var terminalAt time.Time
	reader := &usageCompletionChunkReader{chunks: []string{payload, ": keepalive\n\n"}, beforeRead: func(read int) {
		if read == 1 {
			terminalAt = observedOpenAIUsageCompleted(c)
			require.False(t, terminalAt.IsZero(), "terminal must be captured before the following body read")
			time.Sleep(5 * time.Millisecond)
		}
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(reader)}
	usage, count, _, err := svc.handleOpenAIImagesOAuthNonStreamingResponse(resp, c, "b64_json", "gpt-image-2")
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, 13, usage.InputTokens)
	require.Equal(t, terminalAt, observedOpenAIUsageCompleted(c))
}
