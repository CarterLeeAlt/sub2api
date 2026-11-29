package service

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/opsdelivery"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func mediaCaptureContext(t *testing.T, payload, contentType string) (*gin.Context, *httptest.ResponseRecorder, *http.Response, *opsdelivery.Session, *opsdelivery.Collector, *opsTransportStore) {
	t.Helper()
	store := &opsTransportStore{}
	collector := opsdelivery.NewCollector(store, func() bool { return true })
	t.Cleanup(collector.Stop)
	ctx, session := opsdelivery.WithSession(t.Context(), collector, "media-response")
	session.Start(time.Now(), "model")
	session.Identity(1, 2, 3, true)
	attempt := session.BeginAttempt(time.Now())
	attempt.Headers(time.Now(), 200)
	resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: opsdelivery.ObserveUpstream(ctx, io.NopCloser(strings.NewReader(payload)), contentType, attempt)}
	if contentType != "" {
		resp.Header.Set("Content-Type", contentType)
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil).WithContext(ctx)
	return c, recorder, resp, session, collector, store
}

func completedMediaCapture(t *testing.T, resp *http.Response, session *opsdelivery.Session, collector *opsdelivery.Collector, store *opsTransportStore) opsdelivery.Row {
	t.Helper()
	require.NoError(t, resp.Body.Close())
	session.Finish(time.Now(), "completed")
	collector.Stop()
	require.Len(t, store.rows, 1)
	for _, row := range store.rows {
		return row
	}
	panic("missing row")
}

func TestOpsDeliveryLargeImageJSON(t *testing.T) {
	for _, size := range []int{(2 << 20) - 1, 2 << 20, (2 << 20) + 1, 8 << 20} {
		for _, route := range []string{"native", "direct"} {
			t.Run(fmt.Sprintf("%s/%d", route, size), func(t *testing.T) {
				prefix, suffix := `{"data":[{"b64_json":"`, `"}]}`
				payload := prefix + strings.Repeat("A", size-len(prefix)-len(suffix)) + suffix
				c, rec, resp, session, collector, store := mediaCaptureContext(t, payload, "application/json")
				svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{UpstreamResponseReadMaxBytes: 16 << 20}}}
				var count int
				var err error
				if route == "native" {
					_, count, _, err = svc.handleOpenAIImagesNonStreamingResponse(c.Request.Context(), resp, c, &Account{}, &OpenAIImagesRequest{})
				} else {
					_, count, _, err = svc.handleCodexDirectImagesNonStreamingResponse(resp, c, &OpenAIImagesRequest{ResponseFormat: "b64_json"})
				}
				require.NoError(t, err)
				require.Equal(t, 1, count)
				if route == "native" {
					require.Equal(t, payload, rec.Body.String())
				}
				row := completedMediaCapture(t, resp, session, collector, store)
				require.True(t, row.Timing.ImageGeneration)
				require.Nil(t, row.Timing.FirstContentMs)
				trace := row.Timing.Attempts[0]
				require.False(t, trace.ContentMissing)
				require.Empty(t, trace.ContentMissingReason)
				require.Nil(t, trace.FirstContentMs)
				require.Equal(t, "completed", trace.Outcome)
				require.Equal(t, "validated_image_output", trace.EndReason)
				require.Zero(t, row.UpstreamErrors)
			})
		}
	}
}

func TestOpsDeliveryLargeImageStreams(t *testing.T) {
	image := strings.Repeat("A", 3<<20)
	for _, route := range []string{"native", "direct", "responses", "responses_non_stream"} {
		for _, async := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/async_%t", route, async), func(t *testing.T) {
				payload := `{"type":"image_generation.completed","b64_json":"` + image + `","usage":{"input_tokens":11,"output_tokens":7}}`
				if strings.HasPrefix(route, "responses") {
					payload = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"image_generation_call","id":"image1","result":"` + image + `"}],"usage":{"input_tokens":11,"output_tokens":7}}}`
				}
				wire := "data: " + payload + "\n\ndata: [DONE]\n\n"
				c, rec, resp, session, collector, store := mediaCaptureContext(t, wire, "")
				cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: 8 << 20, SSEEventMaxBytes: 8 << 20, UpstreamResponseReadMaxBytes: 16 << 20}}
				if async {
					cfg.Gateway.ImageStreamDataIntervalTimeout = 1
				}
				svc := &OpenAIGatewayService{cfg: cfg}
				var count int
				var usage OpenAIUsage
				var err error
				switch route {
				case "responses":
					usage, count, _, _, err = svc.handleOpenAIImagesOAuthStreamingResponse(resp, c, time.Now(), "b64_json", "image_generation", "gpt-image-2")
				case "responses_non_stream":
					usage, count, _, err = svc.handleOpenAIImagesOAuthNonStreamingResponse(resp, c, "b64_json", "gpt-image-2")
				default:
					var direct *OpenAIImagesRequest
					if route == "direct" {
						direct = &OpenAIImagesRequest{ResponseFormat: "b64_json", Model: "gpt-image-2"}
					}
					usage, count, _, _, err = svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), direct)
				}
				require.NoError(t, err)
				require.Equal(t, 1, count)
				require.Equal(t, 11, usage.InputTokens)
				require.Equal(t, 7, usage.OutputTokens)
				require.Contains(t, rec.Body.String(), image)
				row := completedMediaCapture(t, resp, session, collector, store)
				require.True(t, row.Timing.ImageGeneration)
				require.False(t, row.Timing.Attempts[0].ContentMissing)
				require.Equal(t, "completed", row.Timing.Attempts[0].Outcome)
				require.Nil(t, row.Timing.Attempts[0].FirstContentMs)
			})
		}
	}
}

func TestOpsDeliveryMixedImageInLargeTerminal(t *testing.T) {
	image := strings.Repeat("A", 3<<20)
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprintf("passthrough_%t", passthrough), func(t *testing.T) {
			wire := "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"plan\"}\n\n" +
				"data: " + `{"type":"response.completed","response":{"status":"completed","output":[{"type":"image_generation_call","result":"` + image + `"}]}}` + "\n\n"
			c, rec, resp, session, collector, store := mediaCaptureContext(t, wire, "")
			resp.Body = &openAIRequestContextReadCloser{ReadCloser: resp.Body, cleanup: func() {}}
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: 8 << 20, StreamDataIntervalTimeout: 1}}, toolCorrector: NewCodexToolCorrector()}
			account := &Account{ID: 1, Platform: PlatformOpenAI}
			var err error
			if passthrough {
				_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
			} else {
				_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "model", "model")
			}
			require.NoError(t, err)
			require.Contains(t, rec.Body.String(), image)
			row := completedMediaCapture(t, resp, session, collector, store)
			require.True(t, row.Timing.ImageGeneration)
			trace := row.Timing.Attempts[0]
			require.Equal(t, "reasoning", trace.FirstContentKind)
			require.NotNil(t, trace.FirstContentMs)
			require.False(t, trace.ContentMissing)
			require.Equal(t, "completed", trace.Outcome)
		})
	}
}

func TestOpsDeliveryImageJSONFailure(t *testing.T) {
	for _, payload := range []string{`{"data":[]}`, `{"error":{"message":"generation failed"}}`, `{"data":[{"b64_json":"truncated`} {
		t.Run(payload, func(t *testing.T) {
			c, _, resp, session, collector, store := mediaCaptureContext(t, payload, "application/json")
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			_, count, _, err := svc.handleCodexDirectImagesNonStreamingResponse(resp, c, &OpenAIImagesRequest{})
			require.Error(t, err)
			require.Zero(t, count)
			session.Finish(time.Now(), "failed")
			row := completedMediaCapture(t, resp, session, collector, store)
			require.Equal(t, "failed", row.Timing.Attempts[0].Outcome)
			require.Equal(t, 1, row.UpstreamErrors)
		})
	}
}

func TestOpsDeliveryImageUpstreamCompletionSurvivesClientWriteFailure(t *testing.T) {
	for _, route := range []string{"native", "direct", "responses"} {
		t.Run(route, func(t *testing.T) {
			payload := `{"type":"image_generation.completed","b64_json":"AA=="}`
			if route == "responses" {
				payload = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"image_generation_call","result":"AA=="}]}}`
			}
			c, _, resp, session, collector, store := mediaCaptureContext(t, "data: "+payload+"\n\ndata: [DONE]\n\n", "")
			c.Writer = &imageLimitDisconnectedWriter{ResponseWriter: c.Writer}
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			var count int
			if route == "responses" {
				_, count, _, _, _ = svc.handleOpenAIImagesOAuthStreamingResponse(resp, c, time.Now(), "b64_json", "image_generation", "gpt-image-2")
			} else {
				var direct *OpenAIImagesRequest
				if route == "direct" {
					direct = &OpenAIImagesRequest{ResponseFormat: "b64_json"}
				}
				_, count, _, _, _ = svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), direct)
			}
			require.Zero(t, count, "upstream images must not be billed as delivered after a failed client write")
			session.Finish(time.Now(), "cancelled")
			row := completedMediaCapture(t, resp, session, collector, store)
			require.Equal(t, "cancelled", row.Outcome)
			require.Equal(t, "completed", row.Timing.Attempts[0].Outcome)
		})
	}
}

func TestOpsDeliveryImageTransportLimitsRemainEnforced(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			payload := `{"data":[{"b64_json":"` + strings.Repeat("A", 2<<20) + `"}]}`
			if stream {
				payload = "data: " + payload + "\n\n"
			}
			c, _, resp, session, collector, store := mediaCaptureContext(t, payload, "application/json")
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{UpstreamResponseReadMaxBytes: 1 << 20, MaxLineSize: 1 << 20}}}
			var err error
			if stream {
				_, _, _, _, err = svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), nil)
			} else {
				_, _, _, err = svc.handleCodexDirectImagesNonStreamingResponse(resp, c, &OpenAIImagesRequest{})
			}
			require.Error(t, err)
			session.Finish(time.Now(), "failed")
			row := completedMediaCapture(t, resp, session, collector, store)
			require.Equal(t, "failed", row.Timing.Attempts[0].Outcome)
			require.True(t, row.Timing.Attempts[0].ContentMissing)
			if stream {
				require.Equal(t, "stream_size_limit", row.Timing.Attempts[0].ContentMissingReason)
			} else {
				require.Equal(t, "response_size_limit", row.Timing.Attempts[0].ContentMissingReason)
			}
		})
	}
}

func TestOpsDeliveryImageJSONFallbackKeepsOriginalFormat(t *testing.T) {
	c, _, resp, session, collector, store := mediaCaptureContext(t, `{"data":[{"b64_json":"AA=="}]}`, "application/json")
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	_, count, _, _, err := svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), &OpenAIImagesRequest{ResponseFormat: "b64_json"})
	require.NoError(t, err)
	require.Equal(t, 1, count)
	row := completedMediaCapture(t, resp, session, collector, store)
	require.Equal(t, "application/json", row.Timing.Attempts[0].ResponseFormat)
	require.Equal(t, "completed", row.Timing.Attempts[0].Outcome)
}

type opsQueuedReadBody struct {
	io.Reader
	eof  chan struct{}
	once sync.Once
}

func (r *opsQueuedReadBody) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.once.Do(func() { close(r.eof) })
	}
	return n, err
}
func (*opsQueuedReadBody) Close() error { return nil }

type opsQueuedWriteBody struct {
	gin.ResponseWriter
	entered, release chan struct{}
	once             sync.Once
}

func (w *opsQueuedWriteBody) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered); <-w.release })
	return w.ResponseWriter.Write(p)
}

func TestOpsDeliveryQueueDoesNotShiftUpstreamTimestamp(t *testing.T) {
	wire := "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"plan\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
	c, _, _, session, collector, store := mediaCaptureContext(t, "", "")
	// A single real Read returns both events. The first client write then blocks
	// the consumer while the producer finishes reading and queueing the terminal.
	reader := &opsQueuedReadBody{Reader: strings.NewReader(wire), eof: make(chan struct{})}
	resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: opsdelivery.ObserveUpstream(c.Request.Context(), reader, "", session.BeginAttempt(time.Now()))}
	writer := &opsQueuedWriteBody{ResponseWriter: c.Writer, entered: make(chan struct{}), release: make(chan struct{})}
	c.Writer = writer
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(writer.release) }) })
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: 8 << 20, StreamDataIntervalTimeout: 1}}, toolCorrector: NewCodexToolCorrector()}
	done := make(chan error, 1)
	go func() {
		_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, &Account{ID: 1, Platform: PlatformOpenAI}, time.Now(), "model", "model")
		done <- err
	}()
	select {
	case <-writer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("client write was not reached")
	}
	select {
	case <-reader.eof:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream reader did not finish while the client write was blocked")
	}
	release.Do(func() { close(writer.release) })
	require.NoError(t, <-done)
	row := completedMediaCapture(t, resp, session, collector, store)
	trace := row.Timing.Attempts[len(row.Timing.Attempts)-1]
	require.NotNil(t, trace.FirstResponseMs)
	require.Equal(t, *trace.FirstResponseMs, *trace.FirstContentMs)
	require.Equal(t, *trace.FirstResponseMs, *trace.EndedMs)
	require.Equal(t, "completed", trace.Outcome)
}

func TestOpsDeliveryMultipleImagesShareOneAttempt(t *testing.T) {
	payload := `{"data":[{"b64_json":"` + strings.Repeat("A", 2<<20) + `"},{"b64_json":"` + strings.Repeat("B", 2<<20) + `"}]}`
	c, _, resp, session, collector, store := mediaCaptureContext(t, payload, "application/json")
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{UpstreamResponseReadMaxBytes: 8 << 20}}}
	_, count, _, err := svc.handleOpenAIImagesNonStreamingResponse(c.Request.Context(), resp, c, &Account{}, &OpenAIImagesRequest{})
	require.NoError(t, err)
	require.Equal(t, 2, count)
	row := completedMediaCapture(t, resp, session, collector, store)
	require.Len(t, row.Timing.Attempts, 1)
	require.True(t, row.Timing.ImageGeneration)
	require.False(t, row.Timing.Attempts[0].ContentMissing)
}

func TestOpsDeliveryImageIdleTimeout(t *testing.T) {
	for _, responses := range []bool{false, true} {
		t.Run(fmt.Sprint(responses), func(t *testing.T) {
			c, _, _, session, collector, store := mediaCaptureContext(t, "", "")
			reader, writer := io.Pipe()
			t.Cleanup(func() { _ = writer.Close() })
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: opsdelivery.ObserveUpstream(c.Request.Context(), reader, "text/event-stream", session.BeginAttempt(time.Now()))}
			t.Cleanup(func() { _ = resp.Body.Close() })
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{ImageStreamDataIntervalTimeout: 1}}}
			var err error
			if responses {
				_, _, _, _, err = svc.handleOpenAIImagesOAuthStreamingResponse(resp, c, time.Now(), "b64_json", "image_generation", "gpt-image-2")
			} else {
				_, _, _, _, err = svc.handleOpenAIImagesStreamingResponse(resp, c, time.Now(), nil)
			}
			require.ErrorContains(t, err, "timeout")
			require.NoError(t, resp.Body.Close())
			session.Finish(time.Now(), "failed")
			row := completedMediaCapture(t, resp, session, collector, store)
			trace := row.Timing.Attempts[len(row.Timing.Attempts)-1]
			require.Equal(t, "failed", trace.Outcome)
			require.Equal(t, "timeout", trace.EndReason)
			require.GreaterOrEqual(t, *trace.EndedMs-trace.StartedMs, 900.)
			require.Equal(t, 1, row.UpstreamErrors)
		})
	}
}
