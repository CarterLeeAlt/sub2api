package opsdelivery

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestProtocolCaptureLargeImageJSON(t *testing.T) {
	for _, size := range []int{maxEventBytes - 64, maxEventBytes, maxEventBytes + 1024, 8 << 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			s, _, start := timingSession(t)
			s.MarkImageGeneration()
			a := s.BeginAttempt(start)
			payload := `{"data":[{"b64_json":"` + strings.Repeat("a", size) + `"}]}`
			body := ObserveUpstream(t.Context(), io.NopCloser(strings.NewReader(payload)), "application/json", a)
			capture := ClaimUpstream(body)
			got, err := io.ReadAll(body)
			require.NoError(t, err)
			require.Equal(t, payload, string(got))
			observed, ok := body.(*upstreamBody)
			require.True(t, ok)
			require.Empty(t, observed.body.data, "raw capture must not buffer the image")
			require.Nil(t, s.row.Timing.Attempts[0].EndedMs, "EOF cannot confirm protocol success")
			at := capture.ReceivedAt()
			capture.Observe(at, gjson.Parse(payload), "", "application/json")
			capture.CompleteImageOutput(at)
			capture.Finish()
			require.NoError(t, body.Close())
			trace := s.row.Timing.Attempts[0]
			require.False(t, trace.ContentMissing)
			require.Nil(t, trace.FirstContentMs)
			require.Equal(t, "completed", trace.Outcome)
			require.Equal(t, "validated_image_output", trace.EndReason)
			require.Equal(t, "eof", trace.TransportEndReason)
		})
	}
}

func TestProtocolCaptureSavedTimeAndAttemptIsolation(t *testing.T) {
	s, _, start := timingSession(t)
	a := s.BeginAttempt(start)
	body := ObserveUpstream(t.Context(), io.NopCloser(strings.NewReader("ignored")), "", a)
	capture := ClaimUpstream(body)
	_, err := io.ReadAll(body)
	require.NoError(t, err)
	received := start.Add(20 * time.Millisecond)
	capture.Observe(received, gjson.Parse(`{"type":"response.reasoning_text.delta","delta":"plan"}`), "", "text/event-stream")
	require.Equal(t, 20., *s.row.Timing.Attempts[0].FirstContentMs)
	s.Finish(start.Add(time.Second), "completed")
	s.Start(start.Add(2*time.Second), "next")
	s.BeginAttempt(start.Add(2 * time.Second))
	capture.Observe(received, gjson.Parse(`{"type":"response.output_item.added","item":{"type":"image_generation_call"}}`), "", "text/event-stream")
	capture.Finish()
	require.False(t, s.row.Timing.ImageGeneration)
	require.Nil(t, s.row.Timing.Attempts[0].EndedMs)
}

func TestProtocolCaptureTransportAndInvalidResponse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		terminal bool
		want     string
	}{
		{"client cancellation", context.Canceled, false, "cancelled"},
		{"timeout", context.DeadlineExceeded, false, "failed"},
		{"terminal before cancellation", context.Canceled, true, "completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, start := timingSession(t)
			a := s.BeginAttempt(start)
			body := ObserveUpstream(t.Context(), io.NopCloser(timingErrorReader{tc.err}), "text/event-stream", a)
			capture := ClaimUpstream(body)
			_, err := io.ReadAll(body)
			require.ErrorIs(t, err, tc.err)
			if tc.terminal {
				capture.Observe(start, gjson.Parse(`{"type":"response.completed"}`), "", "text/event-stream")
			}
			capture.Finish()
			require.Equal(t, tc.want, s.row.Timing.Attempts[0].Outcome)
		})
	}
	t.Run("invalid response at EOF", func(t *testing.T) {
		s, _, start := timingSession(t)
		body := ObserveUpstream(t.Context(), io.NopCloser(strings.NewReader("{truncated")), "application/json", s.BeginAttempt(start))
		capture := ClaimUpstream(body)
		_, err := io.ReadAll(body)
		require.NoError(t, err)
		capture.Invalid("invalid_json")
		capture.CompleteImageOutput(capture.ReceivedAt())
		capture.Finish()
		require.Equal(t, "failed", s.row.Timing.Attempts[0].Outcome)
		require.Equal(t, "invalid_json", s.row.Timing.Attempts[0].ContentMissingReason)
	})
}

func TestLargeWebSocketImageObservationDoesNotCopyPayload(t *testing.T) {
	s, _, start := timingSession(t)
	s.BeginAttempt(start)
	payload := []byte(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"image_generation_call","result":"` + strings.Repeat(`\/`, (3<<20)/2) + `"}]}}`)
	measurement := testing.Benchmark(func(b *testing.B) {
		for range b.N {
			s.UpstreamFrame(start, payload)
		}
	})
	require.Less(t, measurement.AllocedBytesPerOp(), int64(64<<10), "observation must not allocate another image-sized payload")
	require.True(t, s.row.Timing.ImageGeneration)
	require.False(t, s.row.Timing.Attempts[0].ContentMissing)
	require.Equal(t, "completed", s.row.Timing.Attempts[0].Outcome)
}

func TestProtocolCaptureCloseAndPostTerminalData(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprint(terminal), func(t *testing.T) {
			s, _, start := timingSession(t)
			body := ObserveUpstream(t.Context(), io.NopCloser(strings.NewReader("data")), "text/event-stream", s.BeginAttempt(start))
			capture := ClaimUpstream(body)
			_, err := body.Read(make([]byte, 4))
			require.NoError(t, err)
			if terminal {
				capture.Observe(capture.ReceivedAt(), gjson.Parse(`{"type":"response.completed"}`), "", "text/event-stream")
				capture.Invalid("invalid_json")
				capture.Observe(capture.ReceivedAt(), gjson.Parse(`{"type":"response.failed"}`), "", "text/event-stream")
			}
			require.NoError(t, body.Close())
			capture.Finish()
			trace := s.row.Timing.Attempts[0]
			want := "closed"
			if terminal {
				want = "completed"
			}
			require.Equal(t, want, trace.Outcome)
			require.False(t, trace.ContentMissing)
			require.Equal(t, "gateway_close", trace.TransportEndReason)
		})
	}
}
