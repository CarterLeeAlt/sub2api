package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/opsdelivery"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type upstreamTimingStore struct{ rows map[string]opsdelivery.Row }

func (s *upstreamTimingStore) SaveDelivery(_ context.Context, rows []opsdelivery.Row, _ []opsdelivery.Bucket, _ []time.Time) error {
	if s.rows == nil {
		s.rows = make(map[string]opsdelivery.Row)
	}
	for _, row := range rows {
		s.rows[row.ID] = row
	}
	return nil
}

func TestHTTPUpstreamProtocolCaptureThroughWrappers(t *testing.T) {
	store := &upstreamTimingStore{}
	collector := opsdelivery.NewCollector(store, func() bool { return true })
	defer collector.Stop()
	ctx, session := opsdelivery.WithSession(t.Context(), collector, "large-image")
	session.Start(time.Now(), "image-model")
	payload := `{"data":[{"b64_json":"` + strings.Repeat("A", 3<<20) + `"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, payload)
	}))
	defer server.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("{}"))
	require.NoError(t, err)
	response, err := NewHTTPUpstream(nil).Do(req, "", 1, 1)
	require.NoError(t, err)
	capture := opsdelivery.ClaimUpstream(response.Body)
	require.NotNil(t, capture, "tracked and cancellation wrappers must preserve protocol observation")
	capture.ImageTask()
	got, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, payload, string(got))
	capture.Observe(capture.ReceivedAt(), gjson.Parse(payload), "", "application/json")
	capture.CompleteImageOutput(capture.ReceivedAt())
	capture.Finish()
	require.NoError(t, response.Body.Close())
	session.Finish(time.Now(), "completed")
	collector.Stop()
	require.Len(t, store.rows, 1)
	for _, row := range store.rows {
		require.True(t, row.Timing.ImageGeneration)
		require.False(t, row.Timing.Attempts[0].ContentMissing)
		require.Equal(t, "completed", row.Timing.Attempts[0].Outcome)
		require.NotNil(t, row.Timing.Attempts[0].FirstResponseMs)
	}
}

func TestHTTPUpstreamTimingRetriesAndSendBoundary(t *testing.T) {
	store := &upstreamTimingStore{}
	collector := opsdelivery.NewCollector(store, func() bool { return true })
	t.Cleanup(collector.Stop)
	ctx, session := opsdelivery.WithSession(t.Context(), collector, "request")
	session.Start(time.Now(), "model")
	session.Identity(1, 2, 3, true)
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		requests++
		if requests == 1 {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"plan\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n")
	}))
	t.Cleanup(srv.Close)
	for range 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(`{"model":"model"}`))
		require.NoError(t, err)
		resp, err := doUpstreamRequest(srv.Client(), req)
		require.NoError(t, err)
		_, err = io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}
	session.Finish(time.Now(), "completed")
	collector.Stop()
	require.Len(t, store.rows, 1)
	for _, row := range store.rows {
		require.Equal(t, 2, row.Attempts)
		require.Equal(t, 1, row.UpstreamErrors)
		require.Nil(t, row.Timing.FirstContentMs, "upstream content alone is not downstream TTFT")
		for _, attempt := range row.Timing.Attempts {
			require.NotNil(t, attempt.SentMs)
			require.NotNil(t, attempt.HeadersMs)
			require.GreaterOrEqual(t, *attempt.SentMs, attempt.StartedMs)
			require.GreaterOrEqual(t, *attempt.HeadersMs, *attempt.SentMs)
		}
		require.Equal(t, "failed", row.Timing.Attempts[0].Outcome)
		require.Equal(t, "completed", row.Timing.Attempts[1].Outcome)
		require.Equal(t, "reasoning", row.Timing.Attempts[1].FirstContentKind)
	}
}

func TestHTTPUpstreamHeaderlessTerminalAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, mode, payload, outcome, reason string
		hasContent                           bool
	}{
		{"normal terminal then close", "close", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n", "completed", "terminal_event", true},
		{"cancel before content", "cancel", "data: {\"type\":\"response.created\"}\n\n", "cancelled", "client_cancelled", false},
		{"cancel after content", "cancel", "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"plan\"}\n\n", "cancelled", "client_cancelled", true},
		{"timeout", "timeout", "data: {\"type\":\"response.created\"}\n\n", "failed", "timeout", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &upstreamTimingStore{}
			collector := opsdelivery.NewCollector(store, func() bool { return true })
			defer collector.Stop()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			ctx, session := opsdelivery.WithSession(ctx, collector, "headerless")
			session.Start(time.Now(), "model")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header()["Content-Type"] = nil
				_, _ = io.WriteString(w, tc.payload)
				_ = http.NewResponseController(w).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("{}"))
			require.NoError(t, err)
			resp, err := doUpstreamRequest(server.Client(), req)
			require.NoError(t, err)
			require.Empty(t, resp.Header.Get("Content-Type"))
			prefix := make([]byte, len(tc.payload))
			_, err = io.ReadFull(resp.Body, prefix)
			require.NoError(t, err)
			require.Equal(t, tc.payload, string(prefix))
			reading := make(chan struct{})
			readDone := make(chan error, 1)
			go func() { close(reading); _, readErr := resp.Body.Read(make([]byte, 1)); readDone <- readErr }()
			<-reading
			switch tc.mode {
			case "close":
				require.NoError(t, resp.Body.Close())
			case "cancel":
				cancel()
			}
			require.Error(t, <-readDone)
			require.NoError(t, resp.Body.Close())
			session.Finish(time.Now(), tc.outcome)
			collector.Stop()
			require.Len(t, store.rows, 1)
			for _, row := range store.rows {
				trace := row.Timing.Attempts[0]
				require.Equal(t, tc.outcome, trace.Outcome)
				require.Equal(t, tc.reason, trace.EndReason)
				require.Equal(t, "text/event-stream", trace.ResponseFormat)
				require.False(t, trace.ContentMissing)
				require.Equal(t, tc.hasContent, trace.FirstContentMs != nil)
				if tc.mode == "close" {
					require.Equal(t, "gateway_close", trace.TransportEndReason)
				}
			}
		})
	}
}

func TestHTTPUpstreamTimingTimeoutBeforeHeaders(t *testing.T) {
	store := &upstreamTimingStore{}
	collector := opsdelivery.NewCollector(store, func() bool { return true })
	defer collector.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	ctx, session := opsdelivery.WithSession(ctx, collector, "header-timeout")
	session.Start(time.Now(), "model")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	_, err = doUpstreamRequest(server.Client(), req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	session.Finish(time.Now(), "failed")
	collector.Stop()
	for _, row := range store.rows {
		require.Len(t, row.Timing.Attempts, 1)
		trace := row.Timing.Attempts[0]
		require.Equal(t, "failed", trace.Outcome)
		require.Equal(t, "timeout", trace.EndReason)
		require.Nil(t, trace.HeadersMs)
		require.Equal(t, 1, row.UpstreamErrors)
	}
}

func TestHTTPUpstreamDrainContinuousPingsCannotExtendBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = io.WriteString(w, ": ping\n\n")
				_ = http.NewResponseController(w).Flush()
			}
		}
	}))
	defer srv.Close()
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	req, err := http.NewRequestWithContext(pkghttputil.DetachUpstreamContext(client), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := doUpstreamRequest(srv.Client(), req, 40*time.Millisecond)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	cancelClient()
	started := time.Now()
	body, err := io.ReadAll(resp.Body)
	require.Error(t, err)
	require.Contains(t, string(body), ": ping")
	require.Less(t, time.Since(started), time.Second)
}

func TestHTTPUpstreamDrainPreservesLateTerminalUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	req, err := http.NewRequestWithContext(pkghttputil.DetachUpstreamContext(client), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	resp, err := doUpstreamRequest(srv.Client(), req, 200*time.Millisecond)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	cancelClient()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.True(t, strings.Contains(string(body), "output_tokens\":7") && strings.Contains(string(body), "message_stop"))
}
