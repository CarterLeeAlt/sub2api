package opsdelivery

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"
)

type upstreamBody struct {
	io.ReadCloser
	body        Body
	contentType string
}

// ObserveUpstream records parsed content at the read boundary, before conversion
// or downstream buffering. It shares the bounded parser used for downstream SSE.
func ObserveUpstream(body io.ReadCloser, contentType string, attempt *Attempt) io.ReadCloser {
	if attempt == nil {
		return body
	}
	return &upstreamBody{ReadCloser: body, body: Body{Upstream: attempt, streamed: strings.HasPrefix(contentType, "text/event-stream")}, contentType: contentType}
}

func (r *upstreamBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	now := time.Now()
	if n > 0 {
		r.body.Upstream.Response(now)
		r.body.Write(now, r.contentType, p[:n])
	}
	if err != nil {
		r.body.Finish()
		outcome := "completed"
		if errors.Is(err, context.Canceled) {
			outcome = "cancelled"
		} else if err != io.EOF || r.body.StreamFailed() {
			outcome = "failed"
		}
		r.body.Upstream.End(now, outcome)
	}
	return n, err
}

func (r *upstreamBody) Close() error {
	err := r.ReadCloser.Close()
	r.body.Upstream.End(time.Now(), "closed")
	return err
}
