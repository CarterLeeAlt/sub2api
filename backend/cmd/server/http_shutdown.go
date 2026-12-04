package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
)

const requestFinalizationTimeout = 2 * time.Second

// httpServerDrain tracks handler lifetimes, including WebSockets that net/http
// stops tracking once they hijack the connection.
type httpServerDrain struct {
	server *http.Server
	cancel context.CancelFunc

	mu       sync.Mutex
	active   int
	stopping bool
	drained  chan struct{}
}

func trackHTTPServerRequests(server *http.Server) *httpServerDrain {
	ctx, cancel := context.WithCancel(context.Background())
	drain := &httpServerDrain{server: server, cancel: cancel, drained: make(chan struct{})}
	base := httputil.WithUpstreamExecutionContext(ctx, ctx)
	server.BaseContext = func(net.Listener) context.Context { return base }
	next := server.Handler
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		drain.mu.Lock()
		if drain.stopping {
			drain.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		drain.active++
		drain.mu.Unlock()
		defer func() {
			drain.mu.Lock()
			drain.active--
			if drain.stopping && drain.active == 0 {
				close(drain.drained)
			}
			drain.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
	return drain
}

func (d *httpServerDrain) shutdown(ctx context.Context) {
	defer d.cancel()
	err := d.server.Shutdown(ctx)
	d.mu.Lock()
	d.stopping = true
	if d.active == 0 {
		close(d.drained)
	}
	d.mu.Unlock()

	if err == nil {
		select {
		case <-d.drained:
			return
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	log.Printf("Server forced to shut down: %v", err)
	d.cancel()
	if closeErr := d.server.Close(); closeErr != nil {
		log.Printf("Server close: %v", closeErr)
	}

	// Give handler defers time to queue final delivery rows before cleanup
	// stops the delivery collector and closes its database.
	timer := time.NewTimer(requestFinalizationTimeout)
	defer timer.Stop()
	select {
	case <-d.drained:
	case <-timer.C:
		log.Print("Server request finalization timed out")
	}
}
