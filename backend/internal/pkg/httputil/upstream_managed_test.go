package httputil

import (
	"context"
	"testing"
	"time"
)

func TestManagedUpstreamCancellationBypassesClientDrain(t *testing.T) {
	parent, stop := context.WithCancel(context.Background())
	managed := WithUpstreamCancellation(parent)
	attempt, release := NewUpstreamAttemptContext(DetachUpstreamContext(managed, 30*time.Minute), time.Minute)
	defer release()
	stop()
	select {
	case <-attempt.Done():
	case <-time.After(time.Second):
		t.Fatal("managed background job cancellation started a client-drain timer")
	}
}
