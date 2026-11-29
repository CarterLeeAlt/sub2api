package service

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/opsdelivery"
	"github.com/tidwall/gjson"
)

func claimImageDelivery(reader io.Reader) *opsdelivery.Capture {
	capture := opsdelivery.ClaimUpstream(reader)
	capture.ImageTask()
	return capture
}

func observeImageReadError(capture *opsdelivery.Capture, err error) {
	if errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
		capture.Invalid("response_size_limit")
	}
	if errors.Is(err, errSSETransportLimit) {
		capture.Invalid("stream_size_limit")
	}
}

// Use the protocol decoder's complete payload and its saved receive time. The
// JSON view borrows the decoder buffer; Capture retains only scalar metadata.
func observeDeliveryPayload(capture *opsdelivery.Capture, at time.Time, payload []byte, event, format string) {
	if capture == nil {
		return
	}
	if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		capture.Done(at)
		return
	}
	if !gjson.ValidBytes(payload) {
		capture.Invalid("invalid_json")
		return
	}
	capture.Observe(at, parseRawJSONView(payload), event, format)
}

func observeDownstreamLine(capture *opsdelivery.OutputCapture, line, event string) {
	if capture == nil {
		return
	}
	data, ok := extractOpenAISSEDataLine(line)
	if !ok {
		return
	}
	if strings.TrimSpace(data) == "[DONE]" {
		capture.Done()
		return
	}
	if !gjson.Valid(data) {
		capture.Invalid()
		return
	}
	capture.Observe(gjson.Parse(data), event)
}
