package httputil

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUpstreamExecutionSurvivesNestedDrain(t *testing.T) {
	for _, clientFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "active_client", true: "draining_client"}[clientFirst], func(t *testing.T) {
			client, cancelClient := context.WithCancel(t.Context())
			defer cancelClient()
			execution, cancelExecution := context.WithCancel(t.Context())
			defer cancelExecution()
			input := WithUpstreamExecutionContext(client, execution)
			upstream, release := NewUpstreamAttemptContext(DetachUpstreamContext(DetachUpstreamContext(input)), time.Minute)
			defer release()
			if clientFirst {
				cancelClient()
				require.Error(t, input.Err())
				require.NoError(t, upstream.Err())
			}
			cancelExecution()
			select {
			case <-upstream.Done():
			case <-time.After(time.Second):
				t.Fatal("execution fence lost during drain")
			}
		})
	}
}
