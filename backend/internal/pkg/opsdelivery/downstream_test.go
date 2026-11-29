package opsdelivery

import (
	"fmt"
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

func TestOutputCaptureCommitsMeasurementQuality(t *testing.T) {
	for _, tc := range []struct {
		name    string
		observe func(*OutputCapture)
		chars   int64
	}{
		{"snapshot mismatch", func(c *OutputCapture) {
			c.Observe(gjson.Parse(`{"type":"response.output_text.delta","item_id":"text","output_index":0,"delta":"abc"}`), "")
			c.Observe(gjson.Parse(`{"type":"response.output_text.done","item_id":"text","output_index":0,"text":"xyz"}`), "")
		}, 3},
		{"shorter snapshot", func(c *OutputCapture) {
			c.Observe(gjson.Parse(`{"type":"response.output_text.delta","item_id":"text","output_index":0,"delta":"abc"}`), "")
			c.Observe(gjson.Parse(`{"type":"response.output_text.done","item_id":"text","output_index":0,"text":"ab"}`), "")
		}, 3},
		{"empty snapshot", func(c *OutputCapture) {
			c.Observe(gjson.Parse(`{"type":"response.output_text.delta","item_id":"text","output_index":0,"delta":"abc"}`), "")
			c.Observe(gjson.Parse(`{"type":"response.output_text.done","item_id":"text","output_index":0,"text":""}`), "")
		}, 3},
		{"conflicting item identity", func(c *OutputCapture) {
			c.Observe(gjson.Parse(`{"type":"response.output_text.delta","item_id":"first","output_index":0,"delta":"a"}`), "")
			c.Observe(gjson.Parse(`{"type":"response.output_text.delta","item_id":"second","output_index":1,"delta":"b"}`), "")
			c.Observe(gjson.Parse(`{"type":"response.output_text.delta","item_id":"second","output_index":0,"delta":"c"}`), "")
		}, 2},
		{"long item identity", func(c *OutputCapture) {
			c.Observe(gjson.Parse(fmt.Sprintf(`{"type":"response.output_text.delta","item_id":%q,"delta":"unmeasurable"}`, strings.Repeat("x", 513))), "")
		}, 0},
		{"part capacity", func(c *OutputCapture) {
			for i := range maxResponseTextParts + 1 {
				c.Observe(gjson.Parse(fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"text","output_index":0,"content_index":%d,"delta":"a"}`, i)), "")
			}
		}, maxResponseTextParts},
		{"invalid JSON", func(c *OutputCapture) { c.Invalid() }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, commit := range []bool{false, true} {
				t.Run(fmt.Sprintf("commit=%t", commit), func(t *testing.T) {
					s, _, start := timingSession(t)
					body := &Body{Session: s}
					capture := NewOutputCapture(body.ApplyOutput, func() {})
					tc.observe(capture)
					capture.Done()
					body.Flush(start)
					require.False(t, s.row.Incomplete, "unwritten observations must not affect the session")
					require.Zero(t, s.row.Chars)
					if commit {
						capture.Commit()
						require.Zero(t, s.row.Chars, "counts wait for successful flush")
						body.Flush(start.Add(time.Second))
						require.True(t, s.row.Incomplete, "measurement quality must survive parser reuse")
						require.Equal(t, tc.chars, s.row.Chars)
						capture.Commit()
						body.Flush(start.Add(2 * time.Second))
						require.Equal(t, tc.chars, s.row.Chars, "repeated commits cannot duplicate output")
						body.Finish()
						require.Equal(t, "completed", body.Outcome(200, false, false, false), "measurement quality is independent of the request outcome")
					} else {
						capture.Close()
						capture.Commit()
						body.Flush(start.Add(time.Second))
						require.False(t, s.row.Incomplete)
						require.Zero(t, s.row.Chars)
					}
				})
			}
		})
	}
}
