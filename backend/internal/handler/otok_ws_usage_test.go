//go:build unit

package handler

import (
	"context"
	"io"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOtokWSTurnIDOnlyForBilling(t *testing.T) {
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "reused-client")
	var ids otokWSTurnIDs
	upstream := &service.OpenAIForwardResult{OpenAIWSMode: true}
	first := ids.snapshot(ctx, 1, upstream)
	require.Empty(t, upstream.RequestID)
	require.NotEmpty(t, first.RequestID)
	require.Equal(t, first.RequestID, ids.snapshot(ctx, 1, upstream).RequestID)
	second := ids.snapshot(ctx, 2, upstream)
	require.NotEqual(t, first.RequestID, second.RequestID)
	ids.beginAttempt()
	third := ids.snapshot(ctx, 1, upstream)
	require.NotEqual(t, first.RequestID, third.RequestID)
	require.NotEqual(t, second.RequestID, third.RequestID)
	upstream.RequestID = "resp_1"
	require.Same(t, upstream, ids.snapshot(ctx, 2, upstream))
}

func TestOtokWSBillingErrorGuards(t *testing.T) {
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	ctx := context.Background()
	result := &service.OpenAIForwardResult{OpenAIWSMode: true, Usage: service.OpenAIUsage{InputTokens: 5}}
	transport := &service.OtokWSTransportError{Cause: io.ErrUnexpectedEOF}
	require.True(t, otokWSBillableError(ctx, result, transport, false))
	require.False(t, otokWSBillableError(ctx, result, io.ErrUnexpectedEOF, false))
	require.False(t, otokWSScheduleOK(result, io.ErrUnexpectedEOF))
	require.False(t, otokWSBillableError(ctx, result, transport, true))
	require.False(t, otokWSBillableError(ctx, result, &service.UpstreamFailoverError{}, false))
	require.False(t, otokWSBillableError(ctx, nil, io.EOF, false))
	require.False(t, otokWSBillableError(ctx, &service.OpenAIForwardResult{}, io.EOF, false))
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "0")
	require.False(t, otokWSBillableError(ctx, result, transport, false))
	result.ImageCount = 1
	require.True(t, otokWSBillableError(ctx, result, io.ErrUnexpectedEOF, false))
	require.False(t, otokWSBillableError(ctx, result, io.ErrUnexpectedEOF, true))
}
