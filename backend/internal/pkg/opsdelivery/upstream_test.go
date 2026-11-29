package opsdelivery

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

func TestUpstreamMissingContentType(t *testing.T) {
	s, _, start := timingSession(t)
	a := s.BeginAttempt(start)
	a.Headers(start, 200)
	// The production OAuth response has SSE framing and no Content-Type.
	input := "event: response.created\ndata: {\"type\":\"response.created\"}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"
	body := ObserveUpstream(t.Context(), io.NopCloser(strings.NewReader(input)), "", a)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, input, string(got))
	trace := s.row.Timing.Attempts[0]
	require.NotNil(t, trace.FirstContentMs)
	require.False(t, trace.ContentMissing)
	require.Equal(t, "text", trace.FirstContentKind)
	require.Equal(t, "completed", trace.Outcome)
}

func TestUpstreamWireFormats(t *testing.T) {
	for _, tc := range []struct{ name, header, payload, format, kind string }{
		{"mislabeled SSE", "application/json", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: [DONE]\n\n", "text/event-stream", "text"},
		{"one-byte SSE", "Text/Event-Stream; Charset=UTF-8", "event: response.reasoning_text.delta\r\ndata: {\"delta\":\"plan\"}\r\n\r\ndata: [DONE]\r\n\r\n", "text/event-stream", "reasoning"},
		{"line events", "", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\ndata: [DONE]", "text/event-stream", "text"},
		{"multiline JSON event", "", "data: {\"type\":\"response.output_text.delta\",\ndata: \"delta\":\"OK\"}\n\ndata: [DONE]\n\n", "text/event-stream", "text"},
		{"JSON string with SSE words", "", `{"output":[{"type":"message","content":[{"type":"output_text","text":"data: example event: example"}]}]}`, "application/json", "text"},
		{"concatenated Responses events", "", "data: {\"type\":\"response.created\"}{\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: [DONE]\n\n", "text/event-stream", "text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, start := timingSession(t)
			a := s.BeginAttempt(start)
			body := ObserveUpstream(t.Context(), io.NopCloser(iotest.OneByteReader(strings.NewReader(tc.payload))), tc.header, a)
			got, err := io.ReadAll(body)
			require.NoError(t, err)
			require.NoError(t, body.Close())
			require.Equal(t, tc.payload, string(got))
			trace := s.row.Timing.Attempts[0]
			require.Equal(t, tc.format, trace.ResponseFormat)
			require.Equal(t, tc.kind, trace.FirstContentKind)
			require.False(t, trace.ContentMissing)
			require.Equal(t, "completed", trace.Outcome)
		})
	}
}

type timingErrorReader struct{ err error }

func (r timingErrorReader) Read([]byte) (int, error) { return 0, r.err }

func TestUpstreamTerminalSurvivesTransportCancellation(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		for _, internal := range []bool{false, true} {
			t.Run(strings.Join([]string{map[bool]string{false: "no terminal", true: "completed"}[terminal], map[bool]string{false: "client cancel", true: "gateway close"}[internal]}, "/"), func(t *testing.T) {
				s, _, start := timingSession(t)
				a := s.BeginAttempt(start)
				ctx, cancel := context.WithCancelCause(t.Context())
				payload := "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"plan\"}\n\n"
				if terminal {
					payload += "data: {\"type\":\"response.completed\",\"response\":{}}\n\n"
				}
				if internal {
					cancel(ErrUpstreamClosed)
				} else {
					cancel(context.Canceled)
				}
				body := ObserveUpstream(ctx, io.NopCloser(io.MultiReader(strings.NewReader(payload), timingErrorReader{context.Canceled})), "", a)
				_, err := io.ReadAll(body)
				require.ErrorIs(t, err, context.Canceled)
				require.NoError(t, body.Close())
				trace := s.row.Timing.Attempts[0]
				want := "cancelled"
				if internal {
					want = "closed"
				}
				if terminal {
					want = "completed"
					require.Equal(t, "terminal_event", trace.EndReason)
				}
				require.Equal(t, want, trace.Outcome)
				require.NotNil(t, trace.FirstContentMs)
				require.False(t, trace.ContentMissing)
				require.Zero(t, s.row.UpstreamErrors)
			})
		}
	}
}

func TestUpstreamBareErrorCanBeSupersededBySuccess(t *testing.T) {
	s, _, start := timingSession(t)
	a := s.BeginAttempt(start)
	body := ObserveUpstream(t.Context(), io.NopCloser(strings.NewReader("data: {\"type\":\"error\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n")), "", a)
	_, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, "completed", s.row.Timing.Attempts[0].Outcome)
	require.Zero(t, s.row.UpstreamErrors)
}

func TestUpstreamTerminalOutcomesAndMissingReasons(t *testing.T) {
	for _, tc := range []struct{ name, payload, outcome, missing string }{
		{"explicit failure", `{"type":"response.failed","response":{"status":"failed"}}`, "failed", ""},
		{"explicit cancellation", `{"type":"response.cancelled","response":{"status":"cancelled"}}`, "cancelled", ""},
		{"incomplete terminal", `{"type":"response.incomplete","response":{"status":"incomplete"}}`, "failed", ""},
		{"error before done", "{\"type\":\"error\"}\n\ndata: [DONE]", "failed", ""},
		{"nullable error on success", `{"type":"response.completed","error":null,"response":{"status":"completed"}}`, "completed", ""},
		{"invalid first payload", "not-json\n\ndata: [DONE]", "completed", "invalid_json"},
		{"truncated payload", `{"type":"response.output_text.delta","delta":`, "failed", "invalid_json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, start := timingSession(t)
			a := s.BeginAttempt(start)
			body := ObserveUpstream(t.Context(), io.NopCloser(strings.NewReader("data: "+tc.payload+"\n\n")), "", a)
			_, err := io.ReadAll(body)
			require.NoError(t, err)
			require.NoError(t, body.Close())
			trace := s.row.Timing.Attempts[0]
			require.Equal(t, tc.outcome, trace.Outcome)
			require.Equal(t, tc.missing, trace.ContentMissingReason)
			require.Equal(t, tc.missing != "", trace.ContentMissing)
			if tc.outcome == "cancelled" {
				require.Zero(t, s.row.UpstreamErrors)
			}
		})
	}
}
