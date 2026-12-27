//go:build unit

package handler

import (
	"context"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestOtokDisconnectGatewayRoutes(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_BILLING_ACCOUNT_IDS", "7")
	for _, tc := range []struct {
		method, path string
		active       bool
	}{
		{"POST", "/chat/completions", true}, {"POST", "/v1/chat/completions", true}, {"GET", "/v1/responses", true},
		{"POST", "/backend-api/codex/responses", true}, {"POST", "/responses/compact", true}, {"POST", "/v1/messages/count_tokens", false},
		{"POST", "/v1/responses/input_tokens", false}, {"POST", "/v1/messages", true}, {"POST", "/v1beta/models/abc:generateContent", true},
		{"POST", "/v1beta/models/abc:countTokens", false}, {"POST", "/v1beta/interactions", true}, {"POST", "/v1/videos/generations", true},
		{"POST", "/api/v3/contents/generations/tasks", true}, {"POST", "/v1/images/generations", false},
		{"POST", "/v1/alpha/search", true}, {"POST", "/v1/web_search", true}, {"POST", "/v1/x_search", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			router := gin.New()
			router.Use(OtokInboundEndpointMiddleware(30))
			router.NoRoute(func(c *gin.Context) {
				setOpsSelectedAccount(c, 11, service.PlatformOpenAI)
				require.False(t, service.OtokDrainEnabled(c.Request.Context()))
				setOpsSelectedAccount(c, 7, service.PlatformOpenAI)
				require.Equal(t, tc.active, service.OtokDrainEnabled(c.Request.Context()))
				require.Equal(t, tc.active, service.OtokPartialUsageEnabled(c.Request.Context()))
				c.Status(http.StatusNoContent)
			})
			router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil))
		})
	}
}

func TestOtokDisconnectHoldsAcquiredSlot(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	synctest.Test(t, func(t *testing.T) {
		parent, disconnect := context.WithCancel(context.Background())
		ctx, finish := service.OtokWatchBilling(parent, EndpointResponses)
		var released atomic.Int64
		release := wrapReleaseOnDone(ctx, func() { released.Add(1) })
		disconnect()
		synctest.Wait()
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Zero(t, released.Load())
		finish()
		synctest.Wait()
		release()
		require.EqualValues(t, 1, released.Load())
	})
}

func TestOtokDisconnectRecordAfterStoppedPool(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	parent, disconnect := context.WithCancel(context.WithValue(t.Context(), ctxkey.ClientRequestID, "a-test"))
	ctx, finish := service.OtokWatchBilling(parent, EndpointResponses)
	defer finish()
	disconnect()
	require.True(t, service.OtokMustRecord(ctx))
	pool := newStoppedUsageRecordPoolForTest()
	for _, submit := range []func(context.Context, service.UsageRecordTask){
		(&OpenAIGatewayHandler{usageRecordWorkerPool: pool}).submitUsageRecordTask,
		(&GatewayHandler{usageRecordWorkerPool: pool}).submitUsageRecordTask,
	} {
		calls := 0
		submit(ctx, func(worker context.Context) {
			calls++
			require.NoError(t, worker.Err())
			require.Equal(t, "a-test", worker.Value(ctxkey.ClientRequestID))
			require.True(t, service.OtokPartialUsageEnabled(worker))
		})
		require.Equal(t, 1, calls)
	}
}
