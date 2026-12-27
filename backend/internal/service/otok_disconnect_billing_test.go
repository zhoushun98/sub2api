//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/stretchr/testify/require"
)

func TestOtokDrainLimitsAndReplay(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_DRAIN_EXTENDED_SECONDS", "600")
	synctest.Test(t, func(t *testing.T) {
		var requests []context.Context
		for i := 0; i < 4; i++ {
			parent, cancel := context.WithCancel(context.Background())
			parent = context.WithValue(parent, ctxkey.Platform, PlatformGrok)
			ctx, finish := OtokWatchBilling(parent, "/v1/responses")
			defer finish()
			OtokSelectAccount(ctx, []int64{1, 1, 2, 3}[i], 7)
			out := OtokUpstreamRoute(httptest.NewRequestWithContext(httputil.DetachUpstreamContext(ctx), http.MethodPost, "/v1/responses", nil))
			attempt, closeAttempt := httputil.NewUpstreamAttemptContext(out, 180*time.Second)
			defer closeAttempt()
			requests = append(requests, attempt)
			cancel()
			synctest.Wait()
			require.NoError(t, attempt.Err())
			require.NoError(t, OtokSlotContext(ctx).Err())
			retry, release := httputil.NewUpstreamAttemptContext(out, 180*time.Second)
			require.ErrorIs(t, retry.Err(), context.Canceled)
			release()
		}
		time.Sleep(181 * time.Second)
		require.NoError(t, requests[0].Err())
		require.Error(t, requests[1].Err())
		require.NoError(t, requests[2].Err())
		require.Error(t, requests[3].Err())
		time.Sleep(420 * time.Second)
		for _, req := range requests {
			require.ErrorIs(t, req.Err(), context.Canceled)
		}
	})
	otokDrains.mu.Lock()
	defer otokDrains.mu.Unlock()
	require.Equal(t, 0, otokDrains.total)
	require.Empty(t, otokDrains.users)
	require.Empty(t, otokDrains.accounts)
}

func TestOtokDrainNewAndExplicit(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_DRAIN_EXTENDED_SECONDS", "600")
	synctest.Test(t, func(t *testing.T) {
		for _, d := range []time.Duration{180 * time.Second, 900 * time.Second, 1800 * time.Second} {
			parent, cancel := context.WithCancel(context.Background())
			ctx, finish := OtokWatchBilling(parent, "/v1/messages")
			OtokSelectAccount(ctx, 2, 33)
			out := OtokBillableUpstreamContext(ctx)
			if d != 180*time.Second {
				out = httputil.DetachUpstreamContext(ctx, d)
			}
			attempt, release := httputil.NewUpstreamAttemptContext(out, 30*time.Second)
			time.Sleep(10 * time.Minute)
			cancel()
			synctest.Wait()
			time.Sleep(d - time.Second)
			require.NoError(t, attempt.Err())
			time.Sleep(2 * time.Second)
			require.Error(t, attempt.Err())
			require.True(t, otokTrace(ctx).expired.Load())
			release()
			release()
			finish()
			require.Error(t, OtokSlotContext(ctx).Err())
		}
	})
}

func TestOtokDrainRolloutAndContext(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_BILLING_ACCOUNT_IDS", "123, 45")
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, done := OtokWatchBilling(parent, "/v1/messages")
	defer done()
	OtokSelectAccount(ctx, 2, 1)
	require.False(t, OtokPartialUsageEnabled(ctx))
	require.Same(t, ctx, OtokBillableUpstreamContext(ctx))
	OtokSelectAccount(ctx, 2, 45)
	require.True(t, OtokDrainEnabled(ctx))
	require.True(t, otokShouldSettlePartial(ctx, 1, 2))
	async := OtokUsageTraceContext(ctx, context.Background())
	require.Same(t, otokTrace(ctx), otokTrace(async))
	cancel()
	require.NoError(t, async.Err())
	require.Same(t, ctx, OtokBillableUpstreamContext(ctx))
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "0")
	off, cleanup := OtokWatchBilling(context.Background(), "/v1/messages")
	defer cleanup()
	OtokSelectAccount(off, 2, 45)
	require.False(t, OtokDrainEnabled(off))
	require.False(t, OtokPartialUsageEnabled(off))
	require.True(t, OtokPartialUsageEnabled(ctx))
}

func TestOtokDrainExplicitlyDisabled(t *testing.T) {
	t.Setenv("OTOK_DRAIN_ENABLED", "0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.Same(t, ctx, OtokBillableUpstreamContext(ctx))
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "0")
	require.False(t, otokShouldSettlePartial(ctx, 5, 6))
}

func TestOtokDrainShadowAndReceipt(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "")
	ctx, finish := OtokWatchBilling(t.Context(), "/v1/responses")
	defer finish()
	OtokSelectAccount(ctx, 12, 9)
	require.False(t, OtokDrainEnabled(ctx))
	require.False(t, otokShouldSettlePartial(ctx, 120, 45))
	require.False(t, OtokMustRecord(ctx))
	require.True(t, otokTrace(ctx).partial.Load())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/private/v1/responses?token=hidden", nil)
	out := OtokUpstreamRoute(req)
	OtokObserveResponse(out, &http.Response{StatusCode: 200, Header: http.Header{"X-Request-Id": {"req-a"}, "Authorization": {"secret"}}})
	require.Equal(t, "/responses", *otokTrace(ctx).route.Load())
	require.Equal(t, HashUsageRequestPayload([]byte("req-a")), otokTrace(ctx).upstream.Load().requestHash)
	require.Equal(t, int64(1), otokTrace(ctx).attempts.Load())
	OtokUpstreamRoute(req)
	require.Nil(t, otokTrace(ctx).upstream.Load())
	require.Equal(t, int64(2), otokTrace(ctx).attempts.Load())
}

func TestOtokDrainTTLAndRoute(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_BILLING_ENDPOINTS", "/v1/chat/completions")
	t.Setenv("OTOK_DRAIN_EXTENDED_SECONDS", "600")
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			inbound, route string
			minutes, want  int
		}{
			{"/v1/chat/completions", "/v1/responses", 30, 600},
			{"/v1/chat/completions", "/v1/responses", 5, 240},
			{"/v1/chat/completions", "/v1/chat/completions", 30, 180},
			{"/v1/messages", "/v1/responses", 30, 0},
		} {
			parent, cancel := context.WithCancel(context.WithValue(context.Background(), ctxkey.Platform, PlatformOpenAI))
			ctx, finish := OtokWatchBilling(parent, tc.inbound, tc.minutes)
			OtokSelectAccount(ctx, 123, 456)
			req := httptest.NewRequestWithContext(httputil.DetachUpstreamContext(ctx), http.MethodPost, tc.route, nil)
			_, release := httputil.NewUpstreamAttemptContext(OtokUpstreamRoute(req), 180*time.Second)
			cancel()
			synctest.Wait()
			require.Equal(t, int64(tc.want*1000), otokTrace(ctx).budget.Load())
			release()
			finish()
		}
	})
}

func TestOtokDrainGlobalLimit(t *testing.T) {
	limits := otokDrainLimits{accounts: map[int64]int{}, users: map[int64]int{}}
	for i := int64(1); i <= 8; i++ {
		release := limits.acquire(i, i)
		require.NotNil(t, release)
		defer release()
	}
	require.Nil(t, limits.acquire(9, 9))
}

func TestOtokDrainExcludedSlot(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_BILLING_ACCOUNT_IDS", "5")
	t.Setenv("OTOK_BILLING_AUDIT_ENABLED", "0")
	synctest.Test(t, func(t *testing.T) {
		for _, account := range []int64{0, 4, 5} {
			parent, cancel := context.WithCancel(context.Background())
			ctx, done := OtokWatchBilling(parent, "/v1/responses")
			slot := OtokSlotContext(ctx)
			OtokSelectAccount(ctx, 1, account)
			cancel()
			synctest.Wait()
			require.Equal(t, account == 5, slot.Err() == nil)
			done()
			require.Error(t, slot.Err())
		}
	})
}
