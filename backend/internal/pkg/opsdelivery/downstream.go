package opsdelivery

import (
	"time"

	"github.com/tidwall/gjson"
)

// OutputObservation contains only counts, content kinds and protocol state.
// The forwarding parser owns the payload; no image or text is retained here.
type OutputObservation struct {
	counts                                 Counts
	content                                contentEvent
	done, failed, imageGeneration, missing bool
}

// OutputCapture keeps the parser's counters apart from committed writer bytes.
// Commit follows a successful buffer/spool write. The writer publishes those
// counters only after its own successful HTTP Flush.
type OutputCapture struct {
	body    Body
	observe func(OutputObservation)
	close   func()
}

func NewOutputCapture(observe func(OutputObservation), close func()) *OutputCapture {
	return &OutputCapture{body: Body{streamed: true}, observe: observe, close: close}
}

func ClaimDownstream(writer any) *OutputCapture {
	if source, ok := writer.(interface{ BeginDeliveryStream() *OutputCapture }); ok {
		return source.BeginDeliveryStream()
	}
	return nil
}

func (c *OutputCapture) Observe(root gjson.Result, event string) {
	if c != nil {
		c.body.frameRoot(time.Time{}, root, event)
	}
}

func (c *OutputCapture) Done() {
	if c != nil {
		c.body.done = true
	}
}
func (c *OutputCapture) Invalid() {
	if c != nil {
		c.body.missing("invalid_json")
	}
}

func (c *OutputCapture) Commit() {
	if c == nil || c.observe == nil {
		return
	}
	c.observe(OutputObservation{counts: c.body.pending, content: c.body.pendingContent, done: c.body.done, failed: c.body.failed, imageGeneration: c.body.imageGeneration, missing: c.body.measurementMissing})
	c.body.pending = Counts{}
	c.body.pendingContent = contentEvent{}
	c.body.measurementMissing = false
}

// Close discards uncommitted observations, including a failed attempt's spool.
func (c *OutputCapture) Close() {
	if c != nil && c.close != nil {
		c.close()
		c.close = nil
		c.observe = nil
	}
}

func (b *Body) BeginStream() { b.streamed = true }

func (b *Body) ApplyOutput(observation OutputObservation) {
	b.streamed = true
	b.done = observation.done
	b.failed = observation.failed
	b.pending.Chars += observation.counts.Chars
	b.pending.Tokens += observation.counts.Tokens
	b.pending.UnknownChars += observation.counts.UnknownChars
	b.pendingContent.kinds.add(observation.content.kinds)
	if b.pendingContent.kind == "" || b.pendingContent.kind == "media" && observation.content.kind != "" && observation.content.kind != "media" {
		b.pendingContent.kind, b.pendingContent.event = observation.content.kind, observation.content.event
	}
	if observation.imageGeneration {
		b.Session.MarkImageGeneration()
	}
	if observation.missing {
		b.missing("invalid_json")
	}
}
