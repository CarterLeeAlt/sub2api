package opsdelivery

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOutputCaptureLargeMixedImageAndFlush(t *testing.T) {
	s, _, start := timingSession(t)
	body := &Body{Session: s}
	capture := NewOutputCapture(body.ApplyOutput, func() {})
	capture.Observe(gjson.Parse(`{"type":"response.output_text.delta","item_id":"text","output_index":0,"delta":"hello"}`), "")
	body.Flush(start.Add(time.Millisecond))
	require.Nil(t, s.row.Timing.FirstContentMs, "unwritten spool metadata must not reach a keepalive flush")
	capture.Commit()
	require.Nil(t, s.row.Timing.FirstContentMs, "writer bytes alone do not confirm delivery")
	body.Flush(start.Add(2 * time.Millisecond))
	require.Equal(t, 2., *s.row.Timing.FirstContentMs)
	image := strings.Repeat("A", 5<<20)
	capture.Observe(gjson.Parse(`{"type":"response.output_item.done","item":{"type":"image_generation_call","id":"image","result":"`+image+`"}}`), "")
	capture.Observe(gjson.Parse(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","id":"text","content":[{"type":"output_text","text":"hello"}]},{"type":"image_generation_call","id":"image","result":"`+image+`"}]}}`), "")
	capture.Commit()
	body.Flush(start.Add(time.Second))
	capture.Close()
	body.Finish()
	require.EqualValues(t, 5, s.row.Chars)
	require.True(t, s.row.Timing.ImageGeneration)
	require.True(t, s.row.Timing.Kinds.Media)
	require.False(t, s.row.Incomplete)
	require.Equal(t, "completed", body.Outcome(200, false, false, false))
	require.Empty(t, capture.body.line)
	require.Empty(t, capture.body.data)
}

func TestOutputCaptureDiscardedAttempt(t *testing.T) {
	s, _, start := timingSession(t)
	body := &Body{Session: s}
	first := NewOutputCapture(body.ApplyOutput, func() {})
	first.Observe(gjson.Parse(`{"type":"response.output_text.delta","delta":"not sent"}`), "")
	first.Close()
	second := NewOutputCapture(body.ApplyOutput, func() {})
	second.Observe(gjson.Parse(`{"type":"response.output_text.delta","delta":"ok"}`), "")
	second.Done()
	second.Commit()
	body.Flush(start.Add(time.Second))
	require.EqualValues(t, 2, s.row.Chars)
	require.False(t, s.row.Incomplete)
	require.Equal(t, "completed", body.Outcome(200, false, false, false))
}

func TestOutputCaptureInvalidAndFailedEvents(t *testing.T) {
	s, _, start := timingSession(t)
	body := &Body{Session: s}
	capture := NewOutputCapture(body.ApplyOutput, func() {})
	capture.Invalid()
	capture.Observe(gjson.Parse(`{"type":"response.failed","response":{"status":"failed"}}`), "")
	capture.Commit()
	body.Flush(start)
	require.True(t, s.row.Incomplete)
	require.Equal(t, "failed", body.Outcome(200, false, false, false))
}
