package handler

import (
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/opsdelivery"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type deliveryQualityRecorder struct {
	*deliveryFlushRecorder
	failWrite bool
}

func (r *deliveryQualityRecorder) Write(p []byte) (int, error) {
	if r.failWrite {
		return 0, io.ErrClosedPipe
	}
	return r.ResponseRecorder.Write(p)
}

func TestOpsDeliveryReusedParserQualityAndWriteBoundary(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		failWrite, failFlush, discard bool
		chars                         int64
		incomplete                    bool
	}{
		{name: "delivered conflict", chars: 3, incomplete: true},
		{name: "write failed", failWrite: true, incomplete: true},
		{name: "flush failed", failFlush: true, incomplete: true},
		{name: "discarded conflict then clean retry", discard: true, chars: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &deliveryCaptureStore{}
			collector := opsdelivery.NewCollector(store, func() bool { return true })
			t.Cleanup(collector.Stop)
			recorder := &deliveryQualityRecorder{deliveryFlushRecorder: &deliveryFlushRecorder{ResponseRecorder: httptest.NewRecorder()}, failWrite: tc.failWrite}
			if tc.failFlush {
				recorder.failAt = 1
			}
			c, _ := gin.CreateTestContext(recorder)
			writer := acquireOpsCaptureWriter(c.Writer)
			t.Cleanup(func() { releaseOpsCaptureWriter(writer) })
			_, session := opsdelivery.WithSession(t.Context(), collector, "quality")
			session.Start(time.Now(), "model")
			writer.delivery = &opsdelivery.Body{Session: session}
			writer.Header().Set("Content-Type", "text/event-stream")
			capture := writer.BeginDeliveryStream()
			require.NotNil(t, capture)
			first := `{"type":"response.output_text.delta","item_id":"text","delta":"abc"}`
			last := `{"type":"response.output_text.done","item_id":"text","text":"xyz"}`
			capture.Observe(gjson.Parse(first), "")
			capture.Observe(gjson.Parse(last), "")
			capture.Done()
			payload := "data: " + first + "\n\ndata: " + last + "\n\n"
			if tc.discard {
				capture.Close()
				capture = writer.BeginDeliveryStream()
				require.NotNil(t, capture)
				first = `{"type":"response.output_text.delta","delta":"ok"}`
				capture.Observe(gjson.Parse(first), "")
				capture.Done()
				payload = "data: " + first + "\n\n"
			}
			n, err := writer.Write([]byte(payload))
			if tc.failWrite {
				require.ErrorIs(t, err, io.ErrClosedPipe)
				require.Zero(t, n)
			} else {
				require.NoError(t, err)
				require.Equal(t, len(payload), n)
				capture.Commit()
				err = writer.FlushError()
				if tc.failFlush {
					require.ErrorIs(t, err, io.ErrClosedPipe)
				} else {
					require.NoError(t, err)
				}
			}
			capture.Close()
			writer.delivery.Finish()
			session.Finish(time.Now(), writer.delivery.Outcome(writer.Status(), writer.deliveryFailed, false, false))
			collector.Stop()
			require.Len(t, store.rows, 1)
			require.Equal(t, tc.chars, store.rows[0].Chars)
			require.Equal(t, tc.incomplete, store.rows[0].Incomplete)
			if tc.failWrite || tc.failFlush {
				require.Zero(t, store.rows[0].BodyBatches)
				require.Nil(t, store.rows[0].FirstMs)
			} else {
				require.Equal(t, "completed", store.rows[0].Outcome)
				require.Equal(t, 1, store.rows[0].BodyBatches)
			}
		})
	}
}
