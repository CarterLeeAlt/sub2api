package openai_ws_v2

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

type completionClockFrameConn struct {
	FrameConn
	clock *atomic.Int64
	err   error
}

func (c completionClockFrameConn) WriteFrame(context.Context, coderws.MessageType, []byte) error {
	// Advancing the clock models a slow downstream without delaying the test.
	c.clock.Add(int64(time.Minute))
	return c.err
}

func TestRelayUsageCompletionBeforeDownstream(t *testing.T) {
	for _, event := range []string{"response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled", "error", "response.created"} {
		for _, failWrite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail_write=%t", event, failWrite), func(t *testing.T) {
				start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
				var clock atomic.Int64
				clock.Store(start.UnixNano())
				now := func() time.Time { return time.Unix(0, clock.Load()) }
				var writeErr error
				if failWrite {
					writeErr = errors.New("client write failed")
				}
				client := completionClockFrameConn{FrameConn: newPassthroughTestFrameConn(nil, false), clock: &clock, err: writeErr}
				// Missing response ID and arbitrary upstream created_at must not
				// change the local receive timestamp.
				payload := []byte(fmt.Sprintf(`{"type":%q,"response":{"created_at":1,"usage":{"input_tokens":13,"output_tokens":21}}}`, event))
				upstream := newPassthroughTestFrameConn([]passthroughTestFrame{{msgType: coderws.MessageText, payload: payload}}, true)
				var turns []RelayTurnResult
				result, _ := Relay(context.Background(), client, upstream, []byte(`{"type":"response.create","model":"gpt-5.4"}`), RelayOptions{
					Now:               now,
					BeforeWriteClient: func(coderws.MessageType, []byte, bool) error { clock.Add(int64(time.Second)); return nil },
					OnTurnComplete:    func(turn RelayTurnResult) { turns = append(turns, turn) },
				})
				if event == "response.created" {
					require.Empty(t, turns)
					require.NotNil(t, result.PendingTurn)
					require.True(t, result.PendingTurn.UsageCompletedAt.IsZero())
					require.True(t, result.UsageCompletedAt.IsZero())
					require.Equal(t, 13, result.PendingTurn.Usage.InputTokens)
					return
				}
				require.Len(t, turns, 1)
				require.True(t, turns[0].UsageCompletedAt.Equal(start), "%s != %s", turns[0].UsageCompletedAt, start)
				require.True(t, result.UsageCompletedAt.Equal(start))
				require.Equal(t, 13, turns[0].Usage.InputTokens)
				require.Equal(t, 21, turns[0].Usage.OutputTokens)
			})
		}
	}
}

func TestRelayUsageCompletionBareErrorThenFinalUsage(t *testing.T) {
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	state := &relayState{requestModel: "gpt-5.4"}
	errorEvent := observeUpstreamMessage(state, []byte(`{"type":"error","usage":{"input_tokens":1}}`), start, func() time.Time { return start }, nil)
	require.False(t, errorEvent.terminal)
	completed := observeUpstreamMessage(state, []byte(`{"type":"response.failed","response":{"usage":{"input_tokens":13,"output_tokens":21}}}`), start, func() time.Time { return start.Add(time.Second) }, nil)
	var result RelayTurnResult
	emitTurnComplete(func(turn RelayTurnResult) { result = turn }, state, completed)
	require.Equal(t, start.Add(time.Second), result.UsageCompletedAt)
	require.Equal(t, 13, result.Usage.InputTokens)
	require.False(t, finalizePendingBareError(state, start.Add(time.Minute)).terminal)
}
