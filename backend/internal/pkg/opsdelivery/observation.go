package opsdelivery

import (
	"io"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Capture accepts protocol results without retaining their payloads. A capture
// belongs to one upstream attempt, including when a parser runs after a queue.
type Capture struct {
	mu                                sync.Mutex
	attempt                           *Attempt
	body                              Body
	owned                             bool
	finished                          bool
	receivedAt                        time.Time
	transportAt                       time.Time
	transportOutcome, transportReason string
	failureReason                     string
}

func (c *Capture) isOwned() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.owned }

// ClaimUpstream transfers semantic observation to the actual protocol reader.
// Call before its first Read. Transport wrappers expose the same capture rather
// than looking up a mutable session's current attempt.
func ClaimUpstream(reader io.Reader) *Capture {
	for reader != nil {
		if source, ok := reader.(interface{ DeliveryCapture() *Capture }); ok {
			capture := source.DeliveryCapture()
			if capture != nil {
				capture.mu.Lock()
				capture.owned = true
				capture.mu.Unlock()
			}
			return capture
		}
		wrapped, ok := reader.(interface{ UnwrapBody() io.Reader })
		if !ok {
			return nil
		}
		reader = wrapped.UnwrapBody()
	}
	return nil
}

func (c *Capture) read(at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.receivedAt = at
	return c.owned
}

// ReceivedAt is the latest actual body-read boundary. Save it before queueing
// a line/frame, then pass that saved value to Observe.
func (c *Capture) ReceivedAt() time.Time {
	if c == nil {
		return time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.receivedAt
}

// Observe borrows a parsed JSON view only for this call. The measurement keeps
// content kinds and protocol status; it never copies image data or stores text.
func (c *Capture) Observe(at time.Time, root gjson.Result, event, format string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished || c.body.done {
		return
	}
	c.attempt.DetectedFormat(format)
	c.body.streamed = format == "text/event-stream"
	c.body.frameRoot(at, root, event)
}

func (c *Capture) Done(at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return
	}
	c.body.frame(at, []byte("[DONE]"), "")
}

func (c *Capture) Invalid(reason string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished || c.body.done {
		return
	}
	if c.failureReason == "" {
		c.failureReason = reason
	}
	c.attempt.Missing(reason)
}

func (c *Capture) ImageTask() {
	if c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.body.awaitImageOutput = true
		c.attempt.ImageGeneration()
	}
}

func (c *Capture) Reject(at time.Time, reason string) {
	if c != nil {
		if at.IsZero() {
			at = time.Now()
		}
		c.attempt.End(at, "failed", reason)
	}
}

// CompleteImageOutput is called after the image handler validates its output. EOF is
// a transport event, so an HTTP 200 body with no image cannot confirm success.
func (c *Capture) CompleteImageOutput(at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return
	}
	if c.failureReason != "" {
		c.attempt.End(at, "failed", c.failureReason)
		return
	}
	c.body.done = true
	outcome := "completed"
	if c.body.failed {
		outcome = "failed"
	}
	c.attempt.End(at, outcome, "validated_image_output")
}

func (c *Capture) transport(at time.Time, outcome, reason string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.owned {
		return false
	}
	if c.transportReason == "" {
		c.transportAt, c.transportOutcome, c.transportReason = at, outcome, reason
	}
	c.attempt.RecordTransportEnd(reason)
	return true
}

// Finish resolves only an unconfirmed attempt. Confirmed protocol completion
// survives later client-write failures and internal transport cleanup.
func (c *Capture) Finish() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return
	}
	c.finished = true
	at := c.transportAt
	if c.failureReason != "" || c.body.failed {
		at = c.receivedAt
	}
	if at.IsZero() {
		at = time.Now()
	}
	outcome, reason := "failed", "missing_terminal"
	if c.body.failed {
		reason = "protocol_error"
	}
	if c.failureReason != "" {
		reason = c.failureReason
	}
	if c.transportOutcome == "cancelled" || c.transportOutcome == "failed" || (c.transportOutcome == "closed" && c.failureReason == "" && !c.body.failed) {
		at, outcome, reason = c.transportAt, c.transportOutcome, c.transportReason
	}
	c.attempt.End(at, outcome, reason)
}
