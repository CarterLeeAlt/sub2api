package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/opsdelivery"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpsCaptureWriterLargeParsedImages(t *testing.T) {
	for _, failFlush := range []bool{false, true} {
		t.Run(fmt.Sprint(failFlush), func(t *testing.T) {
			store := &deliveryCaptureStore{}
			collector := opsdelivery.NewCollector(store, func() bool { return true })
			defer collector.Stop()
			recorder := &deliveryFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
			if failFlush {
				recorder.failAt = 1
			}
			c, _ := gin.CreateTestContext(recorder)
			writer := acquireOpsCaptureWriter(c.Writer)
			defer releaseOpsCaptureWriter(writer)
			_, session := opsdelivery.WithSession(t.Context(), collector, "large-image")
			session.Start(time.Now(), "model")
			writer.delivery = &opsdelivery.Body{Session: session}
			writer.Header().Set("Content-Type", "text/event-stream")
			capture := opsdelivery.ClaimDownstream(writer)
			require.NotNil(t, capture)
			payload := `{"type":"response.completed","response":{"status":"completed","output":[{"type":"image_generation_call","result":"` + strings.Repeat("A", 5<<20) + `"}]}}`
			capture.Observe(gjson.Parse(payload), "")
			wire := "data: " + payload + "\n\n"
			// A spool or buffered writer may deliver arbitrarily fragmented chunks.
			for offset := 0; offset < len(wire); offset += 4096 {
				_, err := writer.WriteString(wire[offset:min(offset+4096, len(wire))])
				require.NoError(t, err)
			}
			capture.Commit()
			writer.Flush()
			capture.Close()
			writer.delivery.Finish()
			session.Finish(time.Now(), writer.delivery.Outcome(200, writer.deliveryFailed, false, false))
			collector.Stop()
			require.Len(t, store.rows, 1)
			row := store.rows[0]
			if failFlush {
				require.Equal(t, "cancelled", row.Outcome)
				require.Nil(t, row.Timing.FirstOutputMs)
			} else {
				require.Equal(t, "completed", row.Outcome)
				require.False(t, row.Incomplete)
				require.True(t, row.Timing.Kinds.Media)
				require.NotNil(t, row.Timing.FirstOutputMs)
			}
			require.Nil(t, row.Timing.FirstContentMs)
		})
	}
}

type mediaForwardUpstream struct {
	service.HTTPUpstream
	wire string
}

func (u *mediaForwardUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	body := io.NopCloser(strings.NewReader(u.wire))
	session := opsdelivery.From(req.Context())
	attempt := session.BeginAttempt(time.Now())
	attempt.Headers(time.Now(), 200)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: opsdelivery.ObserveUpstream(req.Context(), body, "text/event-stream", attempt)}, nil
}

func TestOpsDeliveryFullForwardLargeMixedImage(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, text := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough_%t/text_%t", passthrough, text), func(t *testing.T) {
				store := &deliveryCaptureStore{}
				collector := opsdelivery.NewCollector(store, func() bool { return true })
				defer collector.Stop()
				image := strings.Repeat("A", 5<<20)
				wire := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"response1\",\"output\":[]}}\n\n"
				textOutput := ""
				if text {
					wire += "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"text\",\"output_index\":0,\"delta\":\"hello\"}\n\n"
					textOutput = `{"type":"message","id":"text","content":[{"type":"output_text","text":"hello"}]},`
				}
				wire += "data: " + `{"type":"response.output_item.done","output_index":1,"item":{"type":"image_generation_call","id":"image","status":"completed","result":"` + image + `"}}` + "\n\n"
				afterImage := ""
				if text {
					wire += "data: {\"type\":\"response.output_text.delta\",\"item_id\":\"text2\",\"output_index\":2,\"delta\":\" done\"}\n\n"
					afterImage = `,{"type":"message","id":"text2","content":[{"type":"output_text","text":" done"}]}`
				}
				wire += "data: " + `{"type":"response.completed","response":{"id":"response1","status":"completed","output":[` + textOutput + `{"type":"image_generation_call","id":"image","status":"completed","result":"` + image + `"}` + afterImage + `],"usage":{"input_tokens":10,"output_tokens":20}}}` + "\n\n"
				// Keep the timed scanner path enabled and allow race instrumentation
				// to process the two 5 MiB frames before the next scanner event.
				cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: 8 << 20, SSEEventMaxBytes: 8 << 20, StreamDataIntervalTimeout: 30}}
				gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, &mediaForwardUpstream{wire: wire}, nil, nil, nil, nil, nil, nil, nil, nil)
				account := &service.Account{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Credentials: map[string]any{"api_key": "test"}, Extra: map[string]any{"openai_passthrough": passthrough}}
				router := gin.New()
				router.Use(OpsErrorLoggerMiddleware(&service.OpsService{Delivery: collector}))
				router.POST("/v1/responses", func(c *gin.Context) {
					setOpsRequestContext(c, "gpt-6-astra", true)
					_, err := gateway.Forward(c.Request.Context(), c, account, []byte(`{"model":"gpt-6-astra","stream":true,"input":"draw an image","tools":[{"type":"image_generation"}]}`))
					require.NoError(t, err)
				})
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{}")))
				require.Equal(t, 200, recorder.Code)
				require.Contains(t, recorder.Body.String(), image)
				collector.Stop()
				require.Len(t, store.rows, 1)
				row := store.rows[0]
				require.Equal(t, "completed", row.Outcome)
				require.False(t, row.Incomplete)
				require.True(t, row.Timing.ImageGeneration)
				require.True(t, row.Timing.Kinds.Media)
				if text {
					require.EqualValues(t, 10, row.Chars)
					require.NotNil(t, row.Timing.FirstContentMs)
				} else {
					require.Zero(t, row.Chars)
					require.Nil(t, row.Timing.FirstContentMs)
				}
			})
		}
	}
}
