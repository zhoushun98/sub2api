package openai_ws_v2

import (
	"context"
	"errors"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

type otokFailedClientWrite struct{ FrameConn }

func (c *otokFailedClientWrite) WriteFrame(context.Context, coderws.MessageType, []byte) error {
	return errors.New("downstream write failed")
}

func TestOtokWSRelayWriteFailureDrainsOneTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client := &otokFailedClientWrite{newPassthroughTestFrameConn(nil, false)}
	upstream := newPassthroughTestFrameConn([]passthroughTestFrame{
		{coderws.MessageText, []byte(`{"type":"response.in_progress","response":{"id":"resp_1","usage":{"input_tokens":4,"output_tokens":2}}}`)},
		{coderws.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":6,"output_tokens":8}}}`)},
		{coderws.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_2","usage":{"input_tokens":99,"output_tokens":88}}}`)},
	}, false)
	var turns []RelayTurnResult
	result, exit := Relay(ctx, client, upstream, []byte(`{"type":"response.create","model":"gpt-5"}`), RelayOptions{
		StartClientAfterFirstDownstream: true, FirstMessageSent: true, OtokTrackTurns: true, UpstreamDrainTimeout: time.Second,
		OnTurnComplete: func(turn RelayTurnResult) { turns = append(turns, turn) },
	})
	require.NotNil(t, exit)
	require.Equal(t, "write_client", exit.Stage)
	require.ErrorContains(t, exit.Err, "downstream write failed")
	require.Nil(t, result.OtokInterrupted)
	require.Len(t, turns, 1)
	require.Equal(t, "resp_1", turns[0].RequestID)
	require.Equal(t, Usage{InputTokens: 6, OutputTokens: 8}, turns[0].Usage)
	require.Equal(t, int64(1), result.DroppedDownstreamFrames)
}

func TestOtokWSRelayDrainDeadlinePreservesOnlyProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client := newPassthroughTestFrameConn(nil, true)
	upstream := newPassthroughTestFrameConn([]passthroughTestFrame{
		{coderws.MessageText, []byte(`{"type":"response.in_progress","response":{"id":"resp_1","usage":{"input_tokens":12,"output_tokens":3,"input_tokens_details":{"cached_tokens":3}}}}`)},
	}, false)
	result, exit := Relay(ctx, client, upstream, []byte(`{"type":"response.create","model":"gpt-5"}`), RelayOptions{
		StartClientAfterFirstDownstream: true, FirstMessageSent: true, OtokTrackTurns: true, UpstreamDrainTimeout: 25 * time.Millisecond,
	})
	require.Nil(t, exit)
	require.NoError(t, ctx.Err())
	require.Zero(t, result.Usage)
	require.NotNil(t, result.OtokInterrupted)
	require.Equal(t, "resp_1", result.OtokInterrupted.RequestID)
	require.Equal(t, Usage{InputTokens: 12, OutputTokens: 3, CacheReadInputTokens: 3}, result.OtokInterrupted.Usage)
}

func TestOtokWSRelaySnapshotsStayInTurn(t *testing.T) {
	state := &relayState{}
	state.otokConfigure(RelayOptions{OtokTrackTurns: true})
	start := time.Now()
	observe := func(message string) observedUpstreamEvent {
		return observeUpstreamMessage(state, []byte(message), start, time.Now, nil)
	}
	state.setPendingTurnStartedAt(start)
	first := observe(`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":9,"output_tokens":7}}}`)
	require.True(t, first.terminal)
	require.Nil(t, state.otokInterrupted(time.Now()))
	require.False(t, observe(`{"type":"response.done","response":{"id":"resp_1","usage":{"input_tokens":99,"output_tokens":98}}}`).terminal)
	state.setPendingTurnStartedAt(time.Now())
	observe(`{"type":"response.created","response":{"id":"resp_2","usage":{"input_tokens":4}}}`)
	require.False(t, observe(`{"type":"response.done","response":{"id":"resp_1","usage":{"input_tokens":99,"output_tokens":98}}}`).terminal)
	observe(`{"type":"response.in_progress","usage":{"output_tokens":3}}`)
	current := state.otokInterrupted(time.Now())
	require.NotNil(t, current)
	require.Equal(t, "resp_2", current.RequestID)
	require.Equal(t, Usage{InputTokens: 4, OutputTokens: 3}, current.Usage)
	require.Equal(t, Usage{InputTokens: 9, OutputTokens: 7}, state.usage)
	final := observe(`{"type":"response.done","usage":{"input_tokens":0,"output_tokens":0}}`)
	require.True(t, final.terminal)
	require.Equal(t, current.Usage, final.usage)
	require.Equal(t, "resp_2", final.responseID)
	require.Nil(t, state.otokInterrupted(time.Now()))
	state.setPendingTurnStartedAt(time.Now())
	anonymous := observe(`{"type":"response.completed","usage":{"input_tokens":1,"output_tokens":2}}`)
	calls := 0
	emitTurnComplete(func(result RelayTurnResult) { calls++; require.Empty(t, result.RequestID) }, state, anonymous)
	require.Equal(t, 1, calls)
}
