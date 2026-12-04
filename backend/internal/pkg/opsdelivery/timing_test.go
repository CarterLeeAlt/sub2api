package opsdelivery

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestContentClassification(t *testing.T) {
	for _, tc := range []struct{ payload, kind string }{
		{`{"type":"response.created"}`, ""},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","summary":[]}}`, ""},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","encrypted_content":"secret"}}`, ""},
		{`{"type":"response.output_text.delta","delta":""}`, ""},
		{`{"type":"response.output_text.delta","delta":"hello"}`, "text"},
		{`{"type":"response.refusal.delta","delta":"no"}`, "refusal"},
		{`{"type":"response.reasoning_text.delta","delta":"thinking"}`, "reasoning"},
		{`{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":"thinking"}}`, "reasoning"},
		{`{"type":"response.function_call_arguments.delta","delta":"{}"}`, "tool"},
		{`{"type":"response.custom_tool_call_input.done","input":"pwd"}`, "tool"},
		{`{"type":"response.output_item.added","item":{"type":"function_call","name":"test","arguments":""}}`, ""},
		{`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"hello"}]}}`, "text"},
		{`{"type":"response.image_generation_call.partial_image","partial_image_b64":"data"}`, "media"},
		{`{"type":"response.failed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"error"}]}]}}`, ""},
		{`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"plan"}}`, "reasoning"},
		{`{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{}"}}`, "tool"},
		{`{"type":"content_block_delta","delta":{"type":"signature_delta","signature":"secret"}}`, ""},
		{`{"choices":[{"delta":{"reasoning_content":"plan"}}]}`, "reasoning"},
		{`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{}"}}]}}]}`, "tool"},
		{`{"choices":[{"delta":{"role":"assistant"}}]}`, ""},
		{`{"choices":[{"message":{"content":"hello"}}]}`, "text"},
		{`{"candidates":[{"content":{"parts":[{"thought":true,"text":"plan"}]}}]}`, "reasoning"},
		{`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{}}}]}}]}`, "tool"},
		{`{"candidates":[{"content":{"parts":[{"inlineData":{"data":"image"}}]}}]}`, "media"},
		{`{"usage":{"output_tokens":100}}`, ""},
		{`{"error":{"message":"failed"},"choices":[{"message":{"content":"error"}}]}`, ""},
	} {
		t.Run(tc.payload, func(t *testing.T) {
			root := gjson.Parse(tc.payload)
			require.Equal(t, tc.kind, classifyContent(root, root.Get("type").String()).kind)
		})
	}
}

func timingSession(t *testing.T) (*Session, *Collector, time.Time) {
	t.Helper()
	c := &Collector{rows: map[string]Row{}, buckets: map[bucketKey]Bucket{}}
	_, s := WithSession(context.Background(), c, "test")
	start := time.Now()
	s.Start(start, "model")
	s.Identity(1, 2, 3, true)
	return s, c, start
}

func TestDeliveryTimingRecordsContentBeforeBodyAndSurvivesLaterLoss(t *testing.T) {
	s, c, start := timingSession(t)
	s.BodyReady(start.Add(100 * time.Millisecond))
	s.Prepared(start.Add(200 * time.Millisecond))
	a := s.BeginAttempt(start.Add(300 * time.Millisecond))
	a.Headers(start.Add(500*time.Millisecond), 200)
	b := Body{Session: s}
	b.Write(start.Add(time.Second), "text/event-stream", []byte("data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"plan\"}\n\n"))
	require.Nil(t, s.row.Timing.FirstContentMs)
	b.Flush(start.Add(time.Second))
	frozen := c.rows[s.row.ID]
	require.Equal(t, 1000., *s.row.Timing.FirstContentMs)
	require.Nil(t, s.row.FirstMs)
	b.Write(start.Add(14*time.Second), "text/event-stream", []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"answer\"}\n\n"))
	b.Flush(start.Add(14 * time.Second))
	s.Missing()
	s.Finish(start.Add(15*time.Second), "cancelled")
	require.Equal(t, 14000., *s.row.FirstMs)
	require.Equal(t, 1000., *s.row.Timing.FirstContentMs)
	require.Empty(t, s.row.Timing.ContentMissing)
	require.True(t, s.row.Incomplete)
	require.Equal(t, "reasoning", s.row.Timing.FirstContentKind)
	require.Equal(t, 1, s.row.Timing.FirstAttempt)
	require.False(t, frozen.Timing.Kinds.Text, "queued snapshots must not share mutable state")
	require.Nil(t, frozen.Timing.Attempts[0].EndedMs)
	require.Equal(t, 15000., *s.row.Timing.EndedMs)
}

func TestDeliveryTimingMissingBeforeContentIsExcluded(t *testing.T) {
	s, _, start := timingSession(t)
	b := Body{Session: s}
	b.Write(start, "text/event-stream", []byte("data: invalid\n\n"))
	b.Write(start.Add(time.Second), "text/event-stream", []byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"answer\"}\n\n"))
	b.Flush(start.Add(time.Second))
	require.Equal(t, "incomplete_capture", s.row.Timing.ContentMissing)
	require.Equal(t, 1000., *s.row.Timing.FirstContentMs)
}

func TestDeliveryTimingAttemptsAndTurnsAreIsolated(t *testing.T) {
	s, _, start := timingSession(t)
	s.SetUpstreamModel("mapped-first")
	first := s.BeginAttempt(start.Add(time.Second))
	first.Headers(start.Add(2*time.Second), 503)
	s.SetUpstreamModel("mapped-second")
	s.Identity(1, 2, 4, true)
	second := s.BeginAttempt(start.Add(3 * time.Second))
	second.Headers(start.Add(4*time.Second), 200)
	s.UpstreamFrame(start.Add(5*time.Second), []byte(`{"type":"response.reasoning_text.delta","delta":"plan"}`))
	s.WSFrame([]byte(`{"type":"response.function_call_arguments.delta","delta":"{}"}`), nil)
	s.WSFrame([]byte(`{"type":"response.completed","response":{"output":[]}}`), nil)
	require.Equal(t, 2, s.row.Timing.FirstAttempt)
	require.Equal(t, 1, s.row.UpstreamErrors)
	require.Equal(t, "mapped-first", s.row.Timing.Attempts[0].Model)
	require.EqualValues(t, 3, *s.row.Timing.Attempts[0].AccountID)
	require.Equal(t, "mapped-second", s.row.Timing.Attempts[1].Model)
	require.EqualValues(t, 4, *s.row.Timing.Attempts[1].AccountID)
	require.Equal(t, 5000., *s.row.Timing.Attempts[1].FirstContentMs)
	s.Start(time.Now(), "next-model")
	first.End(time.Now(), "late_failure", "read_error")
	second.Missing("invalid_json")
	require.Empty(t, s.row.Timing.Attempts)
	require.Equal(t, 0, s.row.Attempts)
	require.Nil(t, s.row.Timing.FirstContentMs)
	require.True(t, s.row.Stream)
	require.EqualValues(t, 2, *s.row.APIKeyID)
	s.BeginAttempt(time.Now())
	require.Equal(t, "next-model", s.row.Timing.Attempts[0].Model)
}

func TestDeliveryUnsupportedContentTypeIsMissing(t *testing.T) {
	s, _, start := timingSession(t)
	body := Body{Session: s}
	body.Write(start, "text/plain", []byte("unparsed content"))
	body.Flush(start)
	require.Equal(t, "incomplete_capture", s.row.Timing.ContentMissing)
	require.Nil(t, s.row.Timing.FirstContentMs)
}

func TestDeliveryImageTaskIncludesMixedOutputAndResetsOnNextTurn(t *testing.T) {
	for _, image := range []string{
		`{"type":"response.image_generation_call.in_progress"}`,
		`{"type":"response.output_item.added","item":{"type":"image_generation_call","status":"in_progress"}}`,
		`{"type":"response.failed","response":{"status":"failed","output":[{"type":"image_generation_call","status":"failed"}]}}`,
		`{"type":"response.output_item.added","item":{"type":"function_call","namespace":"image_gen","name":"imagegen","arguments":""}}`,
		`{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"bytes"}}]}}]}`,
	} {
		t.Run(image, func(t *testing.T) {
			s, _, start := timingSession(t)
			s.BeginAttempt(start)
			s.WSFrame([]byte(`{"type":"response.reasoning_text.delta","delta":"plan"}`), nil)
			require.False(t, s.row.Timing.ImageGeneration)
			s.UpstreamFrame(start, []byte(image))
			require.True(t, s.row.Timing.ImageGeneration)
			s.WSFrame([]byte(`{"type":"response.completed","response":{}}`), nil)
			require.NotNil(t, s.row.Timing.FirstContentMs, "keep diagnostic timestamp while excluding the task from TTFT")
			s.Start(time.Now(), "text-model")
			require.False(t, s.row.Timing.ImageGeneration)
		})
	}
}

func TestDeliveryWebSocketUpstreamTerminalStateAcrossFrames(t *testing.T) {
	s, _, start := timingSession(t)
	s.BeginAttempt(start)
	s.UpstreamFrame(start, []byte(`{"type":"error"}`))
	s.UpstreamFrame(start, []byte(`{"type":"response.completed","response":{}}`))
	require.Equal(t, "completed", s.row.Timing.Attempts[0].Outcome)
	require.Zero(t, s.row.UpstreamErrors)
}

func TestUpstreamParserRetainsTimingWithoutCountingDownstream(t *testing.T) {
	s, _, start := timingSession(t)
	a := s.BeginAttempt(start)
	a.Headers(start, 200)
	input := "event: response.reasoning_text.delta\r\ndata: {\"delta\":\"plan\"}\r\n\r\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n"
	body := ObserveUpstream(t.Context(), io.NopCloser(strings.NewReader(input)), "text/event-stream", a)
	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.Equal(t, input, string(got))
	require.NoError(t, body.Close())
	require.Nil(t, s.row.Timing.FirstContentMs)
	require.Zero(t, s.row.Chars)
	require.Equal(t, "reasoning", s.row.Timing.Attempts[0].FirstContentKind)
	require.Equal(t, "completed", s.row.Timing.Attempts[0].Outcome)
}

func TestDeliveryAttemptOverflowKeepsCounts(t *testing.T) {
	s, _, start := timingSession(t)
	for i := 0; i < maxRecordedAttempts+2; i++ {
		s.BeginAttempt(start).Headers(start, 503)
	}
	require.True(t, s.row.Timing.AttemptsMissing)
	require.Len(t, s.row.Timing.Attempts, maxRecordedAttempts)
	require.Equal(t, maxRecordedAttempts+2, s.row.UpstreamErrors)
}

func TestDeliveryWebSocketTerminalWriteCannotLoseNextTurn(t *testing.T) {
	s, c, _ := timingSession(t)
	writing := make(chan struct{})
	release := make(chan struct{})
	written := make(chan error, 1)
	go func() {
		written <- s.WriteWSFrame([]byte(`{"type":"response.completed","response":{}}`), func() error { close(writing); <-release; return nil })
	}()
	<-writing
	starting := make(chan struct{})
	started := make(chan struct{})
	go func() { close(starting); s.Start(time.Now(), "next-model"); close(started) }()
	<-starting
	close(release)
	require.NoError(t, <-written)
	<-started
	require.Len(t, c.rows, 2)
	require.Equal(t, "next-model", s.row.Model)
	require.Nil(t, s.row.Ended)
	require.Nil(t, s.row.Timing.FirstContentMs)
}

func TestSessionNormalizesWhitespaceModels(t *testing.T) {
	c := &Collector{rows: map[string]Row{}, buckets: map[bucketKey]Bucket{}}
	_, s := WithSession(context.Background(), c, "ws-blank-model")
	s.Start(time.Now(), " \t\n\u00a0\u3000 ")
	require.Empty(t, s.row.Model)
	require.Empty(t, c.rows[s.row.ID].Model)

	s.Dimensions("openai", 2, " \t\n\u00a0 ")
	require.Empty(t, s.row.Model)

	s.Dimensions("openai", 2, " \u00a0gpt-6.2-sol\t\u3000 ")
	require.Equal(t, "gpt-6.2-sol", s.row.Model)
	require.Equal(t, "gpt-6.2-sol", c.rows[s.row.ID].Model)

	s.Dimensions("openai", 2, "\u00a0")
	require.Equal(t, "gpt-6.2-sol", s.row.Model)
	require.Equal(t, "gpt-6.2-sol", c.rows[s.row.ID].Model)

	_, s2 := WithSession(context.Background(), c, "ws-trimmed-model")
	s2.Start(time.Now(), "\u00a0 gpt-6.2-sol \t\u3000")
	require.Equal(t, "gpt-6.2-sol", s2.row.Model)
	require.Equal(t, "gpt-6.2-sol", c.rows[s2.row.ID].Model)
}

func TestUpstreamTimingTerminalStates(t *testing.T) {
	for _, tc := range []struct {
		name, payload, outcome string
		errors                 int
	}{
		{"empty SSE", "", "failed", 1},
		{"early EOF", "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"plan\"}\n\n", "failed", 1},
		{"done", "data: [DONE]\n\n", "completed", 0},
		{"failed status", "data: {\"type\":\"response.done\",\"response\":{\"status\":\"failed\"}}\n\n", "failed", 1},
		{"error pair", "data: {\"type\":\"error\"}\n\ndata: {\"type\":\"response.failed\"}\n\n", "failed", 1},
		{"Gemini done", "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n", "completed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, start := timingSession(t)
			a := s.BeginAttempt(start)
			a.Headers(start, 200)
			body := ObserveUpstream(t.Context(), io.NopCloser(strings.NewReader(tc.payload)), "text/event-stream", a)
			_, err := io.ReadAll(body)
			require.NoError(t, err)
			require.NoError(t, body.Close())
			require.Equal(t, tc.outcome, s.row.Timing.Attempts[0].Outcome)
			require.Equal(t, tc.errors, s.row.UpstreamErrors)
		})
	}
}
