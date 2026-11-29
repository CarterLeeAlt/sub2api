package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/opsdelivery"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type opsTransportStore struct{ rows map[string]opsdelivery.Row }

func (s *opsTransportStore) SaveDelivery(_ context.Context, rows []opsdelivery.Row, _ []opsdelivery.Bucket, _ []time.Time) error {
	if s.rows == nil {
		s.rows = make(map[string]opsdelivery.Row)
	}
	for _, row := range rows {
		s.rows[row.ID] = row
	}
	return nil
}

func TestOpsDeliveryHeaderlessSSEForwarding(t *testing.T) {
	for _, tc := range []struct {
		name        string
		passthrough bool
		interval    int
	}{
		{"native synchronous", false, 0}, {"native asynchronous", false, 1}, {"passthrough", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &opsTransportStore{}
			collector := opsdelivery.NewCollector(store, func() bool { return true })
			defer collector.Stop()
			ctx, session := opsdelivery.WithSession(t.Context(), collector, "headerless-forwarding")
			session.Start(time.Now(), "model")
			a := session.BeginAttempt(time.Now())
			payload := "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"plan\"}\n\n" +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"answer\"}\n\n" +
				"data: {\"type\":\"response.image_generation_call.in_progress\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
			response := &http.Response{StatusCode: 200, Header: http.Header{}, Body: opsdelivery.ObserveUpstream(ctx, io.NopCloser(strings.NewReader(payload)), "", a)}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize, StreamDataIntervalTimeout: tc.interval}}, toolCorrector: NewCodexToolCorrector()}
			account := &Account{ID: 1, Name: "test", Platform: PlatformOpenAI}
			var err error
			if tc.passthrough {
				_, err = svc.handleStreamingResponsePassthrough(ctx, response, c, account, time.Now(), "model", "model")
			} else {
				_, err = svc.handleStreamingResponse(ctx, response, c, account, time.Now(), "model", "model")
			}
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Contains(t, recorder.Body.String(), "answer")
			session.Finish(time.Now(), "completed")
			collector.Stop()
			require.Len(t, store.rows, 1)
			for _, row := range store.rows {
				require.True(t, row.Timing.ImageGeneration)
				trace := row.Timing.Attempts[0]
				require.Equal(t, "reasoning", trace.FirstContentKind)
				require.NotNil(t, trace.FirstContentMs)
				require.False(t, trace.ContentMissing)
				require.Equal(t, "completed", trace.Outcome)
				require.Equal(t, "terminal_event", trace.EndReason)
			}
		})
	}
}

func TestOpsDeliveryWebSocketClientReceiveAndTurns(t *testing.T) {
	store := &opsTransportStore{}
	collector := opsdelivery.NewCollector(store, func() bool { return true })
	t.Cleanup(collector.Stop)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, session := opsdelivery.WithSession(ctx, collector, "connection")
	session.Identity(1, 2, 3, true)
	finished := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, nil)
		if err != nil {
			finished <- err
			return
		}
		defer func() {
			if err := conn.CloseNow(); err != nil {
				t.Errorf("close server websocket: %v", err)
			}
		}()
		client := &openAIWSClientFrameConn{conn: conn, controlCtx: ctx}
		for turn := range 2 {
			if _, _, err = client.ReadFrame(ctx); err != nil {
				finished <- err
				return
			}
			session.Prepared(time.Now())
			attempt := session.BeginAttempt(time.Now())
			attempt.Sent(time.Now())
			firstEvent := `{"type":"response.output_item.added","item":{"type":"reasoning","summary":[]}}`
			if turn == 0 {
				firstEvent = `{"type":"response.image_generation_call.in_progress"}`
			}
			for _, payload := range []string{
				firstEvent,
				`{"type":"response.reasoning_text.delta","delta":"thinking"}`,
			} {
				session.UpstreamFrame(time.Now(), []byte(payload))
				if err = client.WriteFrame(ctx, coderws.MessageText, []byte(payload)); err != nil {
					finished <- err
					return
				}
			}
			// The next body frame is held until the real client confirms receiving reasoning.
			if _, _, err = client.ReadFrame(ctx); err != nil {
				finished <- err
				return
			}
			for _, payload := range []string{
				`{"type":"response.output_text.delta","delta":"answer"}`,
				`{"type":"response.completed","response":{"output":[]}}`,
			} {
				session.UpstreamFrame(time.Now(), []byte(payload))
				if err = client.WriteFrame(ctx, coderws.MessageText, []byte(payload)); err != nil {
					finished <- err
					return
				}
			}
		}
		finished <- nil
	}))
	t.Cleanup(server.Close)
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, client.CloseNow()) }()
	var sentAt, receivedAt []time.Time
	for i := range 2 {
		sentAt = append(sentAt, time.Now())
		require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(fmt.Sprintf(`{"type":"response.create","model":"model-%d"}`, i))))
		for range 2 {
			_, _, err = client.Read(ctx)
			require.NoError(t, err)
		}
		receivedAt = append(receivedAt, time.Now())
		require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"ack"}`)))
		for range 2 {
			_, _, err = client.Read(ctx)
			require.NoError(t, err)
		}
	}
	require.NoError(t, <-finished)
	collector.Stop()
	rows := make([]opsdelivery.Row, 0, len(store.rows))
	for _, row := range store.rows {
		rows = append(rows, row)
	}
	// Consecutive turns can share the same Windows wall-clock timestamp.
	// The request model identifies each turn independently of clock resolution.
	sort.Slice(rows, func(i, j int) bool { return rows[i].Model < rows[j].Model })
	require.Len(t, rows, 2)
	for i, row := range rows {
		require.Equal(t, i == 0, row.Timing.ImageGeneration)
		require.Equal(t, fmt.Sprintf("model-%d", i), row.Model)
		require.False(t, row.Started.Before(sentAt[i]))
		require.Equal(t, "completed", row.Outcome)
		require.Equal(t, "reasoning", row.Timing.FirstContentKind)
		require.Empty(t, row.Timing.ContentMissing)
		require.LessOrEqual(t, *row.Timing.FirstContentMs, float64(receivedAt[i].Sub(row.Started))/float64(time.Millisecond))
		require.GreaterOrEqual(t, *row.FirstMs, *row.Timing.FirstContentMs)
		require.EqualValues(t, 6, row.Chars)
		require.Equal(t, 1, row.Attempts)
		require.Equal(t, "completed", row.Timing.Attempts[0].Outcome)
	}
}
