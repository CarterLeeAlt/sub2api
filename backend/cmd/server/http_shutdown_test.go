package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

func TestHTTPServerDrainWaitsForHTTPAndWebSocketHandlers(t *testing.T) {
	testCtx, stopTest := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopTest()
	shutdownCtx, cancelShutdown := context.WithCancel(testCtx)
	defer cancelShutdown()

	httpStarted := make(chan struct{})
	finishHTTP := make(chan struct{})
	wsCanceled := make(chan error, 1)
	finishWS := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			defer func() {
				select {
				case <-finishWS:
				case <-testCtx.Done():
				}
			}()
			_, _, _ = conn.Read(r.Context())
			wsCanceled <- r.Context().Err()
			return
		}
		close(httpStarted)
		select {
		case <-finishHTTP:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
			w.WriteHeader(http.StatusServiceUnavailable)
		case <-testCtx.Done():
		}
	}))
	drain := trackHTTPServerRequests(server.Config)
	server.Start()
	defer server.Close()
	defer drain.cancel()
	shutdownStarted := make(chan struct{})
	server.Config.RegisterOnShutdown(func() { close(shutdownStarted) })

	ws, _, err := websocket.Dial(testCtx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
	require.NoError(t, err)
	defer func() { _ = ws.CloseNow() }()
	request, err := http.NewRequestWithContext(testCtx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	statuses := make(chan int, 1)
	go func() {
		resp, err := server.Client().Do(request)
		if err != nil {
			statuses <- 0
			return
		}
		_ = resp.Body.Close()
		statuses <- resp.StatusCode
	}()
	waitFor := func(ch <-chan struct{}, message string) {
		t.Helper()
		select {
		case <-ch:
		case <-testCtx.Done():
			t.Fatal(message)
		}
	}
	waitFor(httpStarted, "HTTP handler did not start")
	shutdownDone := make(chan struct{})
	go func() {
		drain.shutdown(shutdownCtx)
		close(shutdownDone)
	}()
	waitFor(shutdownStarted, "HTTP shutdown did not start")
	close(finishHTTP)
	select {
	case status := <-statuses:
		require.Equal(t, http.StatusNoContent, status)
	case <-testCtx.Done():
		t.Fatal("ordinary response did not drain")
	}
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned while WebSocket was active")
	case err := <-wsCanceled:
		t.Fatalf("WebSocket was canceled before the drain deadline: %v", err)
	default:
	}
	cancelShutdown()
	select {
	case err := <-wsCanceled:
		require.ErrorIs(t, err, context.Canceled)
	case <-testCtx.Done():
		t.Fatal("WebSocket did not observe shutdown")
	}
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned before the WebSocket defer")
	default:
	}
	close(finishWS)
	waitFor(shutdownDone, "shutdown did not return after finalization")
}

func TestHTTPServerDrainCancelsDetachedStreamAtDeadline(t *testing.T) {
	streamEnded := make(chan error, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream, release := httputil.NewUpstreamAttemptContext(httputil.DetachUpstreamContext(r.Context()), time.Hour)
		defer release()
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := w.Write([]byte("data: ready\n\n")); err != nil {
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		<-upstream.Done()
		streamEnded <- upstream.Err()
	}))
	drain := trackHTTPServerRequests(server.Config)
	server.Start()
	defer server.Close()
	defer drain.cancel()
	testCtx, cancelTest := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelTest()
	request, err := http.NewRequestWithContext(testCtx, http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	resp, err := server.Client().Do(request)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	ctx, expireDrain := context.WithTimeout(testCtx, 20*time.Millisecond)
	defer expireDrain()
	drain.shutdown(ctx)
	select {
	case err := <-streamEnded:
		require.ErrorIs(t, err, context.Canceled)
	default:
		t.Fatal("detached stream outlived shutdown")
	}
}
