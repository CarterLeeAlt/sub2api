package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/util/logredact"
)

const egressHeartbeatInterval = 20 * time.Minute

// Each refresh worker owns a tracker so its probe cadence and source health are independent.
type egressProbeTracker struct {
	now           func() time.Time
	probeInterval time.Duration
	source        string
	mu            sync.Mutex
	exits         map[string]*egressProbeState
}

type egressProbeState struct {
	inFlight     int
	generation   uint64
	failedAt     time.Time
	nextProbeAt  time.Time
	lastWarnAt   time.Time
	kind         string
	failedProbes int
	skipped      int
}

type egressProbeAttempt struct {
	tracker    *egressProbeTracker
	key        string
	generation uint64
	probe      bool
}

func newEgressProbeTracker(source string, interval time.Duration, now func() time.Time) *egressProbeTracker {
	return &egressProbeTracker{now: now, probeInterval: interval, source: source, exits: make(map[string]*egressProbeState)}
}

func accountEgressKey(account *Account) string {
	if account.ProxyID != nil {
		return "proxy:" + strconv.FormatInt(*account.ProxyID, 10)
	}
	return "direct"
}

func (t *egressProbeTracker) begin(key string) (egressProbeAttempt, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	state := t.exits[key]
	if state == nil {
		state = &egressProbeState{}
		t.exits[key] = state
	}
	probe := state.kind != ""
	if probe && (state.inFlight > 0 || t.now().Before(state.nextProbeAt)) {
		state.skipped++
		return egressProbeAttempt{}, false
	}
	state.inFlight++
	return egressProbeAttempt{tracker: t, key: key, generation: state.generation, probe: probe}, true
}

func (t *egressProbeTracker) isFaulted(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	state := t.exits[key]
	return state != nil && state.kind != ""
}

func (a egressProbeAttempt) requestContext(ctx context.Context) context.Context {
	if a.probe {
		return httpclient.WithSingleReadAttempt(ctx)
	}
	return ctx
}

// finish consumes an admission. Its return value tells the caller whether the
// tracker handles the network failure's logging and retry cadence.
func (a egressProbeAttempt) finish(err error) bool {
	kind, network := classifyEgressNetworkError(err)
	t := a.tracker
	t.mu.Lock()
	state := t.exits[a.key]
	state.inFlight--
	now := t.now()
	level, message := t.record(state, a, err, kind, now)
	summary := *state
	if state.kind == "" && state.inFlight == 0 {
		delete(t.exits, a.key)
	}
	t.mu.Unlock()
	if message != "" {
		fields := []any{"source", t.source, "egress", a.key, "duration", now.Sub(summary.failedAt),
			"failed_probes", summary.failedProbes, "skipped", summary.skipped}
		if network {
			fields = append(fields, "error_kind", kind, "error", egressErrorSample(err))
		}
		slog.Log(context.Background(), level, message, fields...)
	}
	return network
}

func (t *egressProbeTracker) record(state *egressProbeState, a egressProbeAttempt, err error, kind string, now time.Time) (slog.Level, string) {
	if a.generation != state.generation {
		return 0, "" // A healthy request admitted before the outage cannot change it.
	}
	if kind == "" {
		if a.probe && !errors.Is(err, context.Canceled) && (err == nil || egressHTTPStatus(err) >= http.StatusMultipleChoices) {
			// Keep the summary available to finish until the healthy entry is removed.
			state.kind = ""
			return slog.LevelInfo, "egress_probe_recovered"
		}
		return 0, ""
	}
	state.nextProbeAt = now.Add(t.probeInterval)
	if !a.probe {
		state.generation++
		state.kind, state.failedAt, state.lastWarnAt = kind, now, now
		return slog.LevelWarn, "egress_probe_failed"
	}
	state.failedProbes++
	if kind != state.kind || now.Sub(state.lastWarnAt) >= egressHeartbeatInterval {
		state.kind, state.lastWarnAt = kind, now
		return slog.LevelWarn, "egress_probe_still_failing"
	}
	return 0, ""
}

func (t *egressProbeTracker) nextProbeDelay(key string, normalDelay time.Duration) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if state := t.exits[key]; state != nil && state.kind != "" {
		if delay := state.nextProbeAt.Sub(t.now()); delay > 0 {
			return min(delay, normalDelay)
		}
	}
	return normalDelay
}

// quotaTransportKind preserves the transport classification through the existing
// sanitized quota diagnostic without carrying raw credentials or response bodies.
type quotaTransportKind string

func (k quotaTransportKind) Error() string { return string(k) }

func egressHTTPStatus(err error) int {
	if _, local := errors.AsType[quotaLocalError](err); local {
		return 0
	}
	if e, ok := errors.AsType[*UpstreamModelSyncError](err); ok {
		if e.Kind != UpstreamModelSyncErrorUpstream {
			return 0
		}
		if e.StatusCode != 0 {
			return e.StatusCode
		}
	}
	if e, ok := errors.AsType[*codexModelsManifestUpstreamError](err); ok {
		if errors.Is(e.readErr, context.Canceled) {
			return 0
		}
		return e.statusCode
	}
	if e, ok := errors.AsType[*httpclient.HTTPReadError](err); ok {
		return e.StatusCode
	}
	if e, ok := errors.AsType[*httpclient.HTTPStatusError](err); ok {
		return e.StatusCode
	}
	return 0
}

func classifyEgressNetworkError(err error) (string, bool) {
	if err == nil || errors.Is(err, context.Canceled) || egressHTTPStatus(err) >= http.StatusMultipleChoices {
		return "", false
	}
	if _, local := errors.AsType[quotaLocalError](err); local {
		return "", false
	}
	var modelErr *UpstreamModelSyncError
	if errors.As(err, &modelErr) && (modelErr.Kind != UpstreamModelSyncErrorUpstream || modelErr.StatusCode != 0) {
		return "", false
	}
	var manifestErr *codexModelsManifestUpstreamError
	if errors.As(err, &manifestErr) {
		if manifestErr.accountAuth || manifestErr.readErr == nil {
			return "", false
		}
		err = manifestErr.readErr
		if errors.Is(err, context.Canceled) {
			return "", false
		}
	}
	if appErr, ok := errors.AsType[*infraerrors.ApplicationError](err); ok {
		if appErr.Reason == "OPENAI_UPSTREAM_NETWORK_ERROR" {
			if kind, ok := errors.AsType[quotaTransportKind](appErr.Unwrap()); ok {
				return string(kind), true
			}
		}
		return "", false
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "dns_error", true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return "timeout", true
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
		return "connect_error", true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return "transport_error", true
	}
	// CONNECT, SOCKS, and TLS may return plain errors. Match specific transport
	// diagnostics, never arbitrary substrings from HTTP or application errors.
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(err) {
		err = cause
	}
	switch msg := strings.ToLower(err.Error()); {
	case msg == "no such host" || (strings.HasPrefix(msg, "lookup ") && strings.HasSuffix(msg, ": no such host")):
		return "dns_error", true
	case msg == "connection refused", msg == "network is unreachable", msg == "no route to host", msg == "proxy connection failed",
		msg == "unknown error general socks server failure", msg == "unknown error network unreachable",
		msg == "unknown error host unreachable", msg == "unknown error connection refused":
		return "connect_error", true
	case msg == "tls: handshake failure", msg == "remote error: tls: handshake failure", msg == "tls handshake eof":
		return "transport_error", true
	}
	return "", false
}

func egressErrorSample(err error) string {
	if manifestErr, ok := errors.AsType[*codexModelsManifestUpstreamError](err); ok && manifestErr.readErr != nil {
		err = manifestErr.readErr
	}
	// A URL error can include credentials, query values, and secret path segments.
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	return truncate(logredact.RedactText(SanitizeUpstreamErrorMessage(err.Error())), 512)
}
