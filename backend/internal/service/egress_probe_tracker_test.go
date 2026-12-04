package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/stretchr/testify/require"
)

func TestEgressProbeTrackerTransitions(t *testing.T) {
	for _, interval := range []time.Duration{2 * time.Minute, 10 * time.Minute} {
		t.Run(interval.String(), func(t *testing.T) {
			logs, restore := captureStructuredLog(t)
			defer restore()
			now := time.Now()
			tracker := newEgressProbeTracker("test", interval, func() time.Time { return now })
			const key = "proxy:1"
			begin := func(key string, probe bool) egressProbeAttempt {
				t.Helper()
				attempt, ok := tracker.begin(key)
				require.True(t, ok)
				require.Equal(t, probe, attempt.probe)
				return attempt
			}
			skip := func() {
				t.Helper()
				_, ok := tracker.begin(key)
				require.False(t, ok)
			}
			dns := &url.Error{Op: "Get", URL: "https://user:password@example.test/private?key=secret",
				Err: &net.DNSError{Err: "no such host", Name: "example.test", IsNotFound: true}}
			first, concurrent := begin(key, false), begin(key, false)
			require.True(t, first.finish(dns))
			require.False(t, concurrent.finish(nil), "a request admitted before the fault cannot recover it")
			require.True(t, logs.ContainsMessageAtLevel("egress_probe_failed", "warn"))
			require.True(t, logs.ContainsFieldValue("error_kind", "dns_error"))
			require.True(t, logs.ContainsFieldValue("error", "no such host"))
			for _, secret := range []string{"password", "private", "secret"} {
				require.False(t, logs.ContainsFieldValue("error", secret))
			}
			skip()
			begin("direct", false).finish(nil)
			now = now.Add(interval - time.Nanosecond)
			skip()
			now = now.Add(time.Nanosecond)
			for count := 1; count <= int(egressHeartbeatInterval/interval); count++ {
				attempt := begin(key, true)
				skip()
				require.True(t, attempt.finish(dns))
				skip()
				if count < int(egressHeartbeatInterval/interval) {
					require.False(t, logs.ContainsMessage("egress_probe_still_failing"))
				}
				now = now.Add(interval)
			}
			require.True(t, logs.ContainsMessageAtLevel("egress_probe_still_failing", "warn"))
			require.True(t, logs.ContainsFieldValue("failed_probes", strconv.Itoa(int(egressHeartbeatInterval/interval))))
			require.True(t, begin(key, true).finish(syscall.ECONNREFUSED))
			require.True(t, logs.ContainsFieldValue("error_kind", "connect_error"))
			now = now.Add(interval)
			require.False(t, begin(key, true).finish(context.Canceled))
			require.False(t, begin(key, true).finish(newUpstreamModelSyncConfigError("invalid local configuration", nil)))
			require.False(t, begin(key, true).finish(infraerrors.New(502, "LOCAL_CONFIG_ERROR", "could not prepare request")))
			require.True(t, tracker.isFaulted(key))
			require.False(t, logs.ContainsMessage("egress_probe_recovered"))
			require.False(t, begin(key, true).finish(&httpclient.HTTPReadError{StatusCode: http.StatusUnauthorized, Err: io.ErrUnexpectedEOF}))
			require.True(t, logs.ContainsMessageAtLevel("egress_probe_recovered", "info"))
			require.Equal(t, 3*interval, tracker.nextProbeDelay(key, 3*interval))
			first, concurrent = begin(key, false), begin(key, false)
			first.finish(nil)
			concurrent.finish(nil)
			require.Empty(t, tracker.exits)

			logs.mu.Lock()
			defer logs.mu.Unlock()
			var events []string
			for _, event := range logs.events {
				events = append(events, event.Message)
				if event.Message == "egress_probe_recovered" {
					require.Equal(t, key, event.Fields["egress"])
					require.EqualValues(t, int(egressHeartbeatInterval/interval)+1, event.Fields["failed_probes"])
					require.EqualValues(t, 2+2*int(egressHeartbeatInterval/interval), event.Fields["skipped"])
					require.NotEmpty(t, event.Fields["duration"])
				}
			}
			require.Equal(t, []string{"egress_probe_failed", "egress_probe_still_failing", "egress_probe_still_failing", "egress_probe_recovered"}, events)
		})
	}
}

func TestEgressProbeTrackerAdmitsOneConcurrentProbe(t *testing.T) {
	now := time.Now()
	tracker := newEgressProbeTracker("test", time.Minute, func() time.Time { return now })
	initial, _ := tracker.begin("direct")
	initial.finish(context.DeadlineExceeded)
	now = now.Add(time.Minute)
	var group sync.WaitGroup
	admitted := make(chan egressProbeAttempt, 20)
	for range cap(admitted) {
		group.Go(func() {
			if attempt, ok := tracker.begin("direct"); ok {
				admitted <- attempt
			}
		})
	}
	group.Wait()
	require.Len(t, admitted, 1)
	(<-admitted).finish(nil)
}

func TestClassifyEgressNetworkError(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		err        error
	}{
		{"DNS timeout", "dns_error", &net.DNSError{IsTimeout: true}},
		{"operation timeout", "timeout", &net.OpError{Op: "dial", Err: context.DeadlineExceeded}},
		{"deadline", "timeout", context.DeadlineExceeded},
		{"quota redemption database deadline", "", quotaLocalError{fmt.Errorf("read confirmed quota redemption: %w", context.DeadlineExceeded)}},
		{"connection refused", "connect_error", syscall.ECONNREFUSED},
		{"unreachable", "connect_error", errors.New("no route to host")},
		{"proxy", "connect_error", &net.OpError{Op: "proxyconnect", Err: syscall.ENETUNREACH}},
		{"TLS", "transport_error", errors.New("remote error: tls: handshake failure")},
		{"EOF", "transport_error", io.ErrUnexpectedEOF},
		{"manifest body EOF", "transport_error", &codexModelsManifestUpstreamError{err: errors.New("manifest read failed"), readErr: io.ErrUnexpectedEOF, statusCode: 200}},
		{"manifest canceled", "", &codexModelsManifestUpstreamError{err: errors.New("manifest read failed"), readErr: context.Canceled}},
		{"HTTP 401 body EOF", "", &httpclient.HTTPReadError{StatusCode: 401, Err: io.ErrUnexpectedEOF}},
		{"canceled", "", &url.Error{Op: "Get", Err: context.Canceled}},
		{"proxy auth", "", &net.OpError{Op: "proxyconnect", Err: errors.New("Proxy Authentication Required")}},
		{"unknown network diagnostic", "", infraerrors.New(502, "OPENAI_UPSTREAM_NETWORK_ERROR", "generic network error")},
		{"OAuth configuration", "", newUpstreamModelSyncConfigError("OAuth missing", context.DeadlineExceeded)},
		{"quota exhausted", "", infraerrors.New(502, "OPENAI_UPSTREAM_QUOTA_EXHAUSTED", "no route to host")},
		{"upstream business text", "", errors.New("business error: connection refused")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind, ok := classifyEgressNetworkError(fmt.Errorf("refresh: %w", tc.err))
			require.Equal(t, tc.kind, kind)
			require.Equal(t, tc.kind != "", ok)
		})
	}
	for _, code := range []int{401, 403, 404, 429, 500, 502, 503} {
		err := &UpstreamModelSyncError{Kind: UpstreamModelSyncErrorUpstream, StatusCode: code, Err: io.ErrUnexpectedEOF}
		_, ok := classifyEgressNetworkError(err)
		require.False(t, ok, "HTTP %d must not trip the egress tracker", code)
	}
}
