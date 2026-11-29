package opsdelivery

import (
	"slices"
	"time"
)

// Timing stores offsets from this request's monotonic start, in milliseconds.
// Attempts belong to the request (or WebSocket turn), not to the connection.
type Timing struct {
	BodyReadyMs       *float64       `json:"body_ready_ms"`
	PreparedMs        *float64       `json:"prepared_ms"`
	FirstOutputMs     *float64       `json:"first_output_ms"`
	FirstContentMs    *float64       `json:"first_content_ms"`
	FirstContentKind  string         `json:"first_content_kind"`
	FirstContentEvent string         `json:"first_content_event"`
	FirstAttempt      int            `json:"first_content_attempt"`
	ContentMissing    string         `json:"content_missing"`
	Kinds             ContentKinds   `json:"kinds"`
	EndedMs           *float64       `json:"ended_ms"`
	Attempts          []AttemptTrace `json:"attempts"`
	AttemptsMissing   bool           `json:"attempts_missing"`
	ImageGeneration   bool           `json:"image_generation"`
}

type AttemptTrace struct {
	Number               int      `json:"number"`
	AccountID            *int64   `json:"account_id"`
	Model                string   `json:"model"`
	StartedMs            float64  `json:"started_ms"`
	HeadersMs            *float64 `json:"headers_ms"`
	SentMs               *float64 `json:"sent_ms"`
	FirstResponseMs      *float64 `json:"first_response_ms"`
	FirstContentMs       *float64 `json:"first_content_ms"`
	FirstContentKind     string   `json:"first_content_kind"`
	FirstContentEvent    string   `json:"first_content_event"`
	EndedMs              *float64 `json:"ended_ms"`
	Status               int      `json:"status"`
	Outcome              string   `json:"outcome"`
	ContentMissing       bool     `json:"content_missing"`
	ContentMissingReason string   `json:"content_missing_reason"`
	ResponseContentType  string   `json:"response_content_type"`
	ResponseFormat       string   `json:"response_format"`
	EndReason            string   `json:"end_reason"`
	TransportEndReason   string   `json:"transport_end_reason"`
	errorCounted         bool
}

type ContentKinds struct {
	Text      bool `json:"text"`
	Refusal   bool `json:"refusal"`
	Reasoning bool `json:"reasoning"`
	Tool      bool `json:"tool"`
	Media     bool `json:"media"`
}

func (k *ContentKinds) add(other ContentKinds) {
	k.Text = k.Text || other.Text
	k.Refusal = k.Refusal || other.Refusal
	k.Reasoning = k.Reasoning || other.Reasoning
	k.Tool = k.Tool || other.Tool
	k.Media = k.Media || other.Media
}

func (s *Session) offset(at time.Time) float64 {
	return float64(at.Sub(s.started)) / float64(time.Millisecond)
}

func (s *Session) BodyReady(at time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.Timing != nil && s.row.Ended == nil && s.row.Timing.BodyReadyMs == nil {
		s.row.Timing.BodyReadyMs = new(s.offset(at))
		s.save()
	}
}

func (s *Session) Prepared(at time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.Timing != nil && s.row.Ended == nil && s.row.Timing.PreparedMs == nil {
		s.row.Timing.PreparedMs = new(s.offset(at))
		s.save()
	}
}

func (s *Session) Content(at time.Time, event contentEvent) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.Timing == nil || s.row.Ended != nil {
		return
	}
	timing := s.row.Timing
	beforeKinds := timing.Kinds
	timing.Kinds.add(event.kinds)
	changed := beforeKinds != timing.Kinds
	if event.kind != "" && timing.FirstOutputMs == nil {
		timing.FirstOutputMs = new(s.offset(at))
		changed = true
	}
	if event.kind != "" && event.kind != "media" && timing.FirstContentMs == nil {
		timing.FirstContentMs = new(s.offset(at))
		timing.FirstContentKind, timing.FirstContentEvent = event.kind, event.event
		timing.FirstAttempt = s.row.Attempts
		changed = true
	}
	if changed {
		s.save()
	}
}

// snapshot detaches mutable timing metadata from the collector's queued row.
func (s *Session) snapshot() Row {
	row := s.row
	if row.Timing != nil {
		timing := *row.Timing
		timing.Attempts = slices.Clone(timing.Attempts)
		row.Timing = &timing
	}
	return row
}

type Attempt struct {
	session   *Session
	requestID string
	number    int
	overflow  *AttemptTrace
}

const maxRecordedAttempts = 128

func (s *Session) SetUpstreamModel(model string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upstreamModel = model
}

func (s *Session) BeginAttempt(at time.Time) *Attempt {
	if s == nil {
		return nil
	}
	s.upstreamMu.Lock()
	defer s.upstreamMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.Timing == nil || s.row.Ended != nil {
		return nil
	}
	if n := len(s.row.Timing.Attempts); n > 0 {
		previous := &s.row.Timing.Attempts[n-1]
		if previous.EndedMs == nil {
			previous.EndedMs = new(s.offset(at))
			previous.Outcome = "superseded"
		}
	}
	s.row.Attempts++
	s.lastAttemptOpen = true
	trace := AttemptTrace{Number: s.row.Attempts, AccountID: s.row.AccountID, Model: s.row.Model, StartedMs: s.offset(at), Outcome: "active"}
	if s.upstreamModel != "" {
		trace.Model = s.upstreamModel
	}
	var overflow *AttemptTrace
	if len(s.row.Timing.Attempts) < maxRecordedAttempts {
		s.row.Timing.Attempts = append(s.row.Timing.Attempts, trace)
	} else {
		s.row.Timing.AttemptsMissing = true
		overflow = &trace
		s.overflowAttempt = overflow
	}
	s.save()
	a := &Attempt{session: s, requestID: s.row.ID, number: s.row.Attempts, overflow: overflow}
	s.upstreamFrames = &Body{Upstream: a, streamed: true}
	return a
}

func (a *Attempt) update(fn func(*Session, *AttemptTrace)) {
	if a == nil {
		return
	}
	s := a.session
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.ID != a.requestID || s.row.Ended != nil || a.number <= 0 {
		return
	}
	trace := a.overflow
	if a.number <= len(s.row.Timing.Attempts) {
		trace = &s.row.Timing.Attempts[a.number-1]
	}
	if trace == nil {
		return
	}
	previous := *trace
	fn(s, trace)
	if previous != *trace {
		s.save()
	}
}

func (a *Attempt) Headers(at time.Time, status int) {
	a.update(func(s *Session, trace *AttemptTrace) {
		if trace.HeadersMs != nil {
			return
		}
		if status > 0 {
			trace.HeadersMs = new(s.offset(at))
		}
		trace.Status = status
		if status == 0 || status >= 400 {
			trace.EndReason = "http_status"
			if status == 0 {
				trace.EndReason = "transport_error"
			}
			s.failAttemptLocked(trace, status, at)
		}
	})
}

func (s *Session) failAttemptLocked(trace *AttemptTrace, status int, at time.Time) {
	if trace.EndReason == "" {
		trace.EndReason = "stream_failure"
	}
	if !trace.errorCounted {
		trace.errorCounted = true
		if status == 429 || status == 529 {
			s.row.LimitedAttempts++
			trace.Outcome = "limited"
		} else {
			s.row.UpstreamErrors++
			trace.Outcome = "failed"
		}
	}
	if trace.EndedMs == nil {
		trace.EndedMs = new(s.offset(at))
	}
	if trace.Number == s.row.Attempts {
		s.lastAttemptOpen = false
	}
}

func (a *Attempt) Content(at time.Time, event contentEvent) {
	if event.kind == "" {
		return
	}
	a.update(func(s *Session, trace *AttemptTrace) {
		if trace.FirstContentMs == nil && event.kind != "" && event.kind != "media" {
			trace.FirstContentMs = new(s.offset(at))
			trace.FirstContentKind, trace.FirstContentEvent = event.kind, event.event
		}
	})
}

func (a *Attempt) Sent(at time.Time) {
	a.update(func(s *Session, trace *AttemptTrace) {
		if trace.SentMs == nil {
			trace.SentMs = new(s.offset(at))
		}
	})
}

func (a *Attempt) Response(at time.Time) {
	a.update(func(s *Session, trace *AttemptTrace) {
		if trace.FirstResponseMs == nil {
			trace.FirstResponseMs = new(s.offset(at))
		}
	})
}

func (a *Attempt) Missing(reason string) {
	a.update(func(_ *Session, trace *AttemptTrace) {
		if trace.FirstContentMs == nil {
			trace.ContentMissing = true
			if trace.ContentMissingReason == "" {
				trace.ContentMissingReason = reason
			}
		}
	})
}

func (a *Attempt) End(at time.Time, outcome, reason string) {
	a.update(func(s *Session, trace *AttemptTrace) {
		if trace.EndedMs != nil {
			return
		}
		trace.EndReason = reason
		if outcome == "failed" {
			s.failAttemptLocked(trace, trace.Status, at)
			return
		}
		if trace.EndedMs == nil {
			trace.EndedMs = new(s.offset(at))
			trace.Outcome = outcome
			if trace.Number == s.row.Attempts && (outcome == "completed" || outcome == "cancelled") {
				s.lastAttemptOpen = false
			}
		}
	})
}

func (a *Attempt) TransportEnd(at time.Time, outcome, reason string) {
	a.End(at, outcome, reason)
	a.RecordTransportEnd(reason)
}

func (a *Attempt) RecordTransportEnd(reason string) {
	a.update(func(_ *Session, trace *AttemptTrace) {
		if trace.TransportEndReason == "" {
			trace.TransportEndReason = reason
		}
	})
}

func (a *Attempt) DetectedFormat(format string) {
	a.update(func(_ *Session, trace *AttemptTrace) { trace.ResponseFormat = format })
}

func (a *Attempt) IsImageGeneration() bool {
	if a == nil {
		return false
	}
	s := a.session
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.row.ID == a.requestID && s.row.Timing != nil && s.row.Timing.ImageGeneration
}

func (a *Attempt) Format(contentType, format string) {
	a.update(func(_ *Session, trace *AttemptTrace) {
		trace.ResponseContentType = contentType
		trace.ResponseFormat = format
	})
}

func (s *Session) MarkImageGeneration() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.Timing != nil && s.row.Ended == nil && !s.row.Timing.ImageGeneration {
		s.row.Timing.ImageGeneration = true
		s.save()
	}
}

func (a *Attempt) ImageGeneration() {
	a.update(func(s *Session, trace *AttemptTrace) {
		if !s.row.Timing.ImageGeneration {
			s.row.Timing.ImageGeneration = true
			s.save()
		}
	})
}

func (s *Session) UpstreamFrame(at time.Time, payload []byte) {
	if s == nil {
		return
	}
	s.upstreamMu.Lock()
	defer s.upstreamMu.Unlock()
	body := s.upstreamFrames
	if body == nil {
		return
	}
	body.Upstream.Response(at)
	body.frame(at, payload, "")
}
