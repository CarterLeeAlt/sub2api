package service

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
)

// Issue #8933: a CDN in front of the upstream can reset one HTTP/2 TCP
// connection, failing every request multiplexed on it. The upstream keeps
// reading the body and bills the request in full, while the gateway never
// receives the stream (or its usage). The error identifies a transport fault,
// but does not tell the gateway whether replaying the POST is safe.

// openAIUpstreamConnectionResetMarkers are transport error texts that mean the
// established connection or one of its streams was torn down, as opposed to a
// dial, proxy, or timeout failure.
var openAIUpstreamConnectionResetMarkers = []string{
	"connection reset by peer",
	"connection was forcibly closed",
	"unexpected eof",
	"broken pipe",
	"http2: client connection lost",
	"server sent goaway",
	"stream error: stream id",
}

// openAIUpstreamNonResetMarkers veto classification even when the wrapped error text
// also carries a reset signature. Dial, DNS and deadline failures need
// different handling and must keep their existing classification.
var openAIUpstreamNonResetMarkers = []string{
	"connection refused",
	"no route to host",
	"network is unreachable",
	"no such host",
	"dial tcp",
	"proxyconnect",
	"timeout",
	"deadline exceeded",
	"context canceled",
}

// isOpenAIUpstreamConnectionResetError reports whether err is a reset/EOF that
// happened on an already-established upstream connection. Timeouts, context
// cancellation and dialing failures are explicitly excluded: they are not the
// same class of transport fault.
func isOpenAIUpstreamConnectionResetError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	// A reset during the TCP/TLS handshake belongs to dialing, not to an
	// established connection: nothing was sent upstream yet, so the normal
	// reachability handling must own it.
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	for _, marker := range openAIUpstreamNonResetMarkers {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	if errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) {
		return true
	}
	for _, marker := range openAIUpstreamConnectionResetMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
