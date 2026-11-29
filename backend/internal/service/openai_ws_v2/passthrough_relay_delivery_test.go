package openai_ws_v2

import (
	"context"
	"errors"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

type deliveryFailureFrameConn struct {
	FrameConn
	err error
}

func (c deliveryFailureFrameConn) WriteFrame(context.Context, coderws.MessageType, []byte) error {
	return c.err
}

func TestRelay_ImageDeliverySettlesAfterWrite(t *testing.T) {
	for _, writeErr := range []error{nil, errors.New("client write failed")} {
		t.Run(relayErrorString(writeErr), func(t *testing.T) {
			client := deliveryFailureFrameConn{FrameConn: newPassthroughTestFrameConn(nil, false), err: writeErr}
			upstream := newPassthroughTestFrameConn([]passthroughTestFrame{{msgType: coderws.MessageText, payload: []byte(`{"type":"response.completed","response":{"id":"resp_delivery","usage":{"input_tokens":13,"output_tokens":21}}}`)}}, true)
			var order []string
			var turns []RelayTurnResult
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, exit := Relay(ctx, client, upstream, []byte(`{"type":"response.create","model":"gpt-5.4"}`), RelayOptions{
				OnClientFrameDelivered: func(coderws.MessageType, []byte) { order = append(order, "delivered") },
				OnTurnComplete:         func(turn RelayTurnResult) { order = append(order, "settled"); turns = append(turns, turn) },
				AfterClientWrite:       func(coderws.MessageType, []byte, error) { order = append(order, "lifecycle_released") },
			})
			if writeErr == nil {
				require.Nil(t, exit)
				require.Equal(t, []string{"delivered", "settled", "lifecycle_released"}, order)
			} else {
				require.NotNil(t, exit)
				require.Equal(t, []string{"settled", "lifecycle_released"}, order)
			}
			require.Len(t, turns, 1)
			require.Equal(t, 13, turns[0].Usage.InputTokens)
			require.Equal(t, 21, turns[0].Usage.OutputTokens)
		})
	}
}

func TestRelay_ImageDeliveryDuplicateTerminalSettlesOnce(t *testing.T) {
	frame := passthroughTestFrame{msgType: coderws.MessageText, payload: []byte(`{"type":"response.completed","response":{"id":"resp_repeated","usage":{"input_tokens":13,"output_tokens":21}}}`)}
	var turns []RelayTurnResult
	result, exit := Relay(context.Background(), newPassthroughTestFrameConn(nil, false), newPassthroughTestFrameConn([]passthroughTestFrame{frame, frame}, true), []byte(`{"type":"response.create","model":"gpt-5.4"}`), RelayOptions{OnTurnComplete: func(turn RelayTurnResult) { turns = append(turns, turn) }})
	require.Nil(t, exit)
	require.Len(t, turns, 1)
	require.Equal(t, 13, result.Usage.InputTokens)
	require.Equal(t, 21, result.Usage.OutputTokens)
}

func TestRelay_ImageDeliveryMissingResponseIDStillSettles(t *testing.T) {
	var turns []RelayTurnResult
	_, exit := Relay(context.Background(), newPassthroughTestFrameConn(nil, false), newPassthroughTestFrameConn([]passthroughTestFrame{{msgType: coderws.MessageText, payload: []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":13,"output_tokens":21}}}`)}}, true), []byte(`{"type":"response.create","model":"gpt-5.4"}`), RelayOptions{OnTurnComplete: func(turn RelayTurnResult) { turns = append(turns, turn) }})
	require.Nil(t, exit)
	require.Len(t, turns, 1)
	require.Equal(t, 13, turns[0].Usage.InputTokens)
}

func TestRelay_ImageDeliveryInterruptedTurnRetainsKnownUsage(t *testing.T) {
	result, exit := Relay(context.Background(), newPassthroughTestFrameConn(nil, false), newPassthroughTestFrameConn([]passthroughTestFrame{{msgType: coderws.MessageText, payload: []byte(`{"type":"response.created","response":{"id":"resp_interrupted","usage":{"input_tokens":13,"output_tokens":21}}}`)}}, true), []byte(`{"type":"response.create","model":"gpt-5.4"}`), RelayOptions{})
	require.NotNil(t, exit)
	require.NotNil(t, result.PendingTurn)
	require.Equal(t, "resp_interrupted", result.PendingTurn.RequestID)
	require.Equal(t, 13, result.PendingTurn.Usage.InputTokens)
	require.Equal(t, 21, result.PendingTurn.Usage.OutputTokens)
}

func TestRelay_ImageDeliveryRecoveredSameTurnSettlesOnce(t *testing.T) {
	frames := []passthroughTestFrame{
		{msgType: coderws.MessageText, payload: []byte(`{"type":"response.created","response":{"id":"resp_recovered"}}`)},
		{msgType: coderws.MessageText, payload: []byte(`{"type":"error","usage":{"input_tokens":3,"output_tokens":1},"error":{"message":"recoverable"}}`)},
		{msgType: coderws.MessageText, payload: []byte(`{"type":"response.completed","response":{"id":"resp_recovered","usage":{"input_tokens":13,"output_tokens":21}}}`)},
	}
	var turns []RelayTurnResult
	result, exit := Relay(context.Background(), newPassthroughTestFrameConn(nil, false), newPassthroughTestFrameConn(frames, true), []byte(`{"type":"response.create","model":"gpt-5.4"}`), RelayOptions{OnTurnComplete: func(turn RelayTurnResult) { turns = append(turns, turn) }})
	require.Nil(t, exit)
	require.Len(t, turns, 1)
	require.Equal(t, 13, result.Usage.InputTokens)
	require.Equal(t, 21, result.Usage.OutputTokens)
}

func TestRelay_ImageDeliveryTurnModelCapturedBeforeClientWrite(t *testing.T) {
	state := &relayState{requestModel: "first-model"}
	observed := observeUpstreamMessage(state, []byte(`{"type":"response.completed","response":{"id":"resp_first","usage":{"input_tokens":13,"output_tokens":21}}}`), time.Now(), time.Now, nil)
	state.setRequestModel("next-model")
	var result RelayTurnResult
	emitTurnComplete(func(turn RelayTurnResult) { result = turn }, state, observed)
	require.Equal(t, "first-model", result.RequestModel)
}
