package opsdelivery

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

// ErrUpstreamClosed identifies an internal body close, not a client cancellation.
var ErrUpstreamClosed = errors.New("upstream body closed by gateway")

type upstreamBody struct {
	io.ReadCloser
	body        Body
	contentType string
	ctx         context.Context
	format      string
	probe       []byte
	capture     *Capture
}

// ObserveUpstream records parsed content at the read boundary, before conversion
// or downstream buffering. It shares the bounded parser used for downstream SSE.
func ObserveUpstream(ctx context.Context, body io.ReadCloser, contentType string, attempt *Attempt) io.ReadCloser {
	if attempt == nil {
		return body
	}
	contentType = strings.TrimSpace(strings.ToLower(contentType))
	if len(contentType) > 120 {
		contentType = contentType[:120]
	}
	r := &upstreamBody{ReadCloser: body, body: Body{Upstream: attempt, streamed: strings.HasPrefix(contentType, "text/event-stream")}, contentType: contentType, ctx: ctx}
	r.capture = &Capture{attempt: attempt, body: Body{Upstream: attempt}}
	if strings.HasPrefix(contentType, "image/") || strings.HasPrefix(contentType, "audio/") || strings.HasPrefix(contentType, "video/") {
		r.format = contentType
	}
	attempt.Format(contentType, r.format)
	return r
}

func (r *upstreamBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	now := time.Now()
	if n > 0 {
		r.body.Upstream.Response(now)
		if !r.capture.read(now) {
			r.observe(now, p[:n])
		}
	}
	if err != nil {
		owned := r.capture.isOwned()
		if !owned && len(r.probe) > 0 {
			r.body.Upstream.Missing("unrecognized_framing")
			r.probe = nil
		}
		if !owned && err == io.EOF {
			r.body.finishUpstream(now)
		} else if !owned {
			r.body.Finish()
		}
		outcome, reason := "completed", "eof"
		var timeout net.Error
		switch {
		case errors.Is(context.Cause(r.ctx), ErrUpstreamClosed):
			outcome, reason = "closed", "gateway_close"
		case errors.Is(err, context.Canceled):
			outcome, reason = "cancelled", "client_cancelled"
		case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout():
			outcome, reason = "failed", "timeout"
		case err != io.EOF:
			outcome, reason = "failed", "read_error"
		case !owned && r.body.StreamFailed():
			outcome, reason = "failed", "missing_terminal"
		}
		if !r.capture.transport(now, outcome, reason) {
			r.body.Upstream.TransportEnd(now, outcome, reason)
		}
	}
	return n, err
}

func (r *upstreamBody) Close() error {
	err := r.ReadCloser.Close()
	if !r.capture.isOwned() {
		r.body.Finish()
	}
	if !r.capture.transport(time.Now(), "closed", "gateway_close") {
		r.body.Upstream.TransportEnd(time.Now(), "closed", "gateway_close")
	}
	return err
}

func (r *upstreamBody) DeliveryCapture() *Capture { return r.capture }

func (r *upstreamBody) observe(at time.Time, p []byte) {
	if r.format == "" {
		n := min(len(p), 512-len(r.probe))
		r.probe = append(r.probe, p[:n]...)
		prefix := bytes.TrimSpace(bytes.TrimPrefix(r.probe, []byte{0xef, 0xbb, 0xbf}))
		switch {
		case openai.HasSSEFraming(prefix) || bytes.HasPrefix(prefix, []byte(":")):
			r.format = "text/event-stream"
		case bytes.HasPrefix(prefix, []byte("{")) || bytes.HasPrefix(prefix, []byte("[")):
			r.format = "application/json"
		case len(r.probe) == 512:
			r.format = "unknown"
			r.body.Upstream.Missing("unrecognized_framing")
		default:
			return
		}
		r.body.Upstream.Format(r.contentType, r.format)
		if r.format != "unknown" {
			r.body.Write(at, r.format, bytes.TrimPrefix(r.probe, []byte{0xef, 0xbb, 0xbf}))
		}
		r.probe = nil
		p = p[n:]
	}
	if len(p) > 0 && r.format != "unknown" {
		r.body.Write(at, r.format, p)
	}
}
