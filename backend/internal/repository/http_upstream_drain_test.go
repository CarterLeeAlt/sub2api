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
