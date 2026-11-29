package opsdelivery

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpsDeliveryObservesVisibleWritesAcrossMinute(t *testing.T) {
	start := time.Date(2026, 11, 28, 5, 55, 56, 0, time.UTC)
	collector := &Collector{rows: map[string]Row{}, buckets: map[bucketKey]Bucket{}}
	_, session := WithSession(context.Background(), collector, "request")
	session.Start(start, "model")
	session.Attempt(503)
	session.Attempt(200)
	body := Body{Session: session}
	write := func(after time.Duration, data string) {
		body.Write(start.Add(after), "text/event-stream", []byte(data))
	}
	write(time.Second, "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"hidden\"}\n\n")
	write(time.Second, "data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"tool\"}\n\n")
	write(2*time.Second, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"01234")
	write(2*time.Second, "56789\"}\r\n\r\n")
	flush := func(after time.Duration) { body.Flush(start.Add(after)) }
	flush(2 * time.Second)
	write(6*time.Second, "data: {\"type\":\"response.output_text.delta\",\"delta\":\""+strings.Repeat("测", 80)+"\"}\n\n")
	flush(6 * time.Second)
	write(7*time.Second, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":100000,\"input_tokens_details\":{\"cached_tokens\":100000}},\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"0123456789"+strings.Repeat("测", 80)+"\"}]}]}}\n\n")
	flush(7 * time.Second)
	session.Finish(start.Add(7*time.Second), body.Outcome(200, false, false, false))
	row := session.row
	require.EqualValues(t, 2000, *row.FirstMs)
	require.EqualValues(t, 20, float64(row.Chars-row.FirstChars)*1000 / *row.SpanMs)
	require.EqualValues(t, 90, row.Chars)
	require.EqualValues(t, 90, row.UnknownChars)
	require.Equal(t, 2, row.BodyBatches)
	require.False(t, row.Incomplete)
	require.EqualValues(t, 2, row.Attempts)
	require.EqualValues(t, 1, row.UpstreamErrors)
	require.Equal(t, "completed", row.Outcome)
	require.Len(t, collector.buckets, 2)
	require.EqualValues(t, 10, collector.buckets[bucketKey{row.ID, start.Truncate(Window).Unix()}].Chars)
	require.EqualValues(t, 80, collector.buckets[bucketKey{row.ID, start.Add(6 * time.Second).Truncate(Window).Unix()}].Chars)
}

func TestOpsDeliverySingleWriteAndTerminalState(t *testing.T) {
	start := time.Now()
	collector := &Collector{rows: map[string]Row{}, buckets: map[bucketKey]Bucket{}}
	_, session := WithSession(context.Background(), collector, "request")
	session.Start(start, "model")
	body := Body{Session: session}
	body.Write(start.Add(time.Second), "text/event-stream", []byte("data: {\"choices\":[{\"delta\":{\"content\":\"ab\"},\"logprobs\":{\"content\":[{\"bytes\":[97,98]}]}}]}\n\n"))
	require.Nil(t, session.row.FirstMs)
	body.Flush(start.Add(2 * time.Second))
	require.EqualValues(t, 1, session.row.Tokens)
	require.EqualValues(t, 2000, *session.row.FirstMs)
	require.Zero(t, *session.row.SpanMs)
	require.Equal(t, "failed", body.Outcome(200, false, false, false))
	require.Equal(t, "cancelled", body.Outcome(200, true, false, false))
	body.Write(start.Add(2*time.Second), "text/event-stream", []byte("data: [DONE]\n\n"))
	require.Equal(t, "completed", body.Outcome(200, false, false, false))
}

func TestOpsDeliveryCountsEarlyResponsesTextOncePerPart(t *testing.T) {
	for _, early := range []string{
		`{"type":"response.content_part.added","item_id":"first","output_index":0,"part":{"type":"output_text","text":"你好"}}`,
		`{"type":"response.output_text.done","item_id":"first","output_index":0,"text":"你好"}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"first","type":"message","content":[{"type":"output_text","text":"你好"}]}}`,
	} {
		collector := &Collector{rows: map[string]Row{}, buckets: map[bucketKey]Bucket{}}
		_, session := WithSession(t.Context(), collector, "request")
		start := time.Now()
		session.Start(start, "model")
		body := Body{Session: session}
		write := func(payload string) {
			body.Write(start, "text/event-stream", []byte("data: "+payload+"\r\r"))
		}
		write(early)
		write(`{"type":"response.refusal.done","item_id":"first","content_index":1,"refusal":"sorry"}`)
		require.Zero(t, session.row.Chars)
		body.Flush(start.Add(2 * time.Second))
		write(`{"type":"response.output_text.delta","item_id":"second","output_index":1,"delta":"x"}`)
		write(`{"type":"response.output_text.delta","output_index":1,"delta":"y"}`)
		body.Flush(start.Add(5 * time.Second))
		write(`{"type":"response.completed","response":{"output":[{"id":"first","type":"message","content":[{"type":"output_text","text":"你好"},{"type":"refusal","refusal":"sorry"}]},{"id":"second","type":"message","content":[{"type":"output_text","text":"xyz"}]}]}}`)
		body.Flush(start.Add(6 * time.Second))
		body.Finish()
		require.EqualValues(t, 2000, *session.row.FirstMs)
		require.EqualValues(t, 4000, *session.row.SpanMs)
		require.EqualValues(t, 7, session.row.FirstChars)
		require.EqualValues(t, 10, session.row.Chars)
		require.Equal(t, 3, session.row.BodyBatches)
		require.False(t, session.row.Incomplete)
	}
}

func TestOpsDeliveryPreservesFlushedTextOnInterrupt(t *testing.T) {
	collector := &Collector{rows: map[string]Row{}, buckets: map[bucketKey]Bucket{}}
	_, session := WithSession(t.Context(), collector, "request")
	start := time.Now()
	session.Start(start, "model")
	body := Body{Session: session}
	body.Write(start, "text/event-stream", []byte("event: response.output_text.delta\r\ndata: {\"delta\":\"seen\"}\r\n\r"))
	body.Flush(start.Add(time.Second))
	body.Write(start, "text/event-stream", []byte("\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"pending\"}\n\n"))
	body.Finish()
	require.True(t, session.row.Incomplete)
	require.EqualValues(t, 4, session.row.Chars)
	require.Equal(t, 1, session.row.BodyBatches)
}

func TestOpsDeliveryWebSocketTextStateIsPerTurn(t *testing.T) {
	collector := &Collector{rows: map[string]Row{}, buckets: map[bucketKey]Bucket{}}
	_, session := WithSession(t.Context(), collector, "request")
	for range 2 {
		session.Start(time.Now(), "model")
		session.Identity(1, 2, 3, true)
		session.WSFrame([]byte(`{"type":"response.content_part.added","item_id":"message","output_index":0,"part":{"type":"output_text","text":"ab"}}`), nil)
		session.WSFrame([]byte(`{"type":"response.output_text.delta","item_id":"message","delta":"c"}`), nil)
		session.WSFrame([]byte(`{"type":"response.completed","response":{"output":[{"id":"message","type":"message","content":[{"type":"output_text","text":"abc"}]}]}}`), nil)
		require.EqualValues(t, 2, session.row.FirstChars)
		require.EqualValues(t, 3, session.row.Chars)
		require.Equal(t, 2, session.row.BodyBatches)
		require.Equal(t, "completed", session.row.Outcome)
	}
	require.Len(t, collector.rows, 2)
}
