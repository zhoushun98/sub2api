//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestOtokVideoBillingBoundedContext(t *testing.T) {
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	parent, disconnected := context.WithCancel(t.Context())
	disconnected()
	for _, endpoint := range []service.GrokMediaEndpoint{service.SeedanceEndpointCreate, service.SeedanceEndpointStatus, service.GrokMediaEndpointVideoContent, service.GrokMediaEndpointVideosGenerations} {
		ctx, done := otokVideoBillingContext(parent, endpoint)
		require.NoError(t, ctx.Err())
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), 4*time.Second)
		done()
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	}
	t.Setenv("OTOK_DRAIN_ENABLED", "0")
	ctx, done := otokVideoBillingContext(parent, service.SeedanceEndpointCreate)
	defer done()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

func TestOtokVideoPricingTimeFrozenAtCreate(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_VIDEO_RECONCILE_ENABLED", "1")
	create, done := service.OtokWatchBilling(t.Context(), EndpointSeedanceTasks)
	defer done()
	pending := &service.GrokVideoPendingBilling{CreatedAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano), OtokUseCreatedAt: otokVideoReconcileEnabled(create)}
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "0")
	t.Setenv("OTOK_VIDEO_RECONCILE_ENABLED", "0")
	require.Equal(t, pending.CreatedAt, otokVideoPricingAt(pending).Format(time.RFC3339Nano))
	pending.OtokUseCreatedAt = false
	require.True(t, otokVideoPricingAt(pending).IsZero())
	require.True(t, otokVideoCreatedAt("bad").IsZero())
	require.True(t, otokVideoCreatedAt("9999-12-31T00:00:00Z").IsZero())
}

func TestOtokVideoAmbiguousCreateNoReplay(t *testing.T) {
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	h, slots, _, upstream := newGrokMediaSlotHandler(t, false, false)
	upstream.call = func(*http.Request, int64) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }
	c, _ := grokMediaSlotContext(t.Context(), true)
	h.GrokVideoGeneration(c)
	require.Equal(t, 1, upstream.calls)
	slots.assertReleased(t)
}

func TestOtokVideoContentFailureClaimsOnce(t *testing.T) {
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	cfg := &config.Config{}
	bindings := &grokMediaSlotBindings{}
	billing := &asyncVideoBillingRepo{applied: make(chan string, 3)}
	logs := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 3)}
	gateway := service.NewOpenAIGatewayService(nil, logs, billing, nil, nil, nil, bindings, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, nil, nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	h := &OpenAIGatewayHandler{gatewayService: gateway}
	ctx, cancel := context.WithCancel(t.Context())
	c, _ := grokMediaSlotContext(ctx, false)
	key, _ := middleware.GetAPIKeyFromContext(c)
	key.Group.RateMultiplier = 1
	subject, _ := middleware.GetAuthSubjectFromContext(c)
	account := &service.Account{ID: 1, Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey}
	res := &service.OpenAIForwardResult{ResponseID: "task", VideoCount: 1, VideoDurationSeconds: 6, Model: "grok-imagine-video"}
	cancel()
	claim := func() {
		h.otokVideoContentFailure(c, zap.NewNop(), key, subject, nil, account, service.GrokMediaEndpointVideoContent, "task", res)
	}
	claim()
	require.Empty(t, bindings.billed)
	pending := service.GrokVideoPendingBilling{Model: res.Model, VideoResolution: "720p"}
	require.NoError(t, gateway.StoreGrokVideoPendingBilling(t.Context(), "task", subject.UserID, key.ID, pending))
	claim()
	claim()
	require.Nil(t, prepareGrokVideoCompletionBilling(t.Context(), h, zap.NewNop(), key, subject, "task", res))
	require.Len(t, billing.applied, 1)
	require.Equal(t, service.StableGrokVideoBillingRequestID("task"), <-billing.applied)
}

type otokVideoKeyRepo struct {
	service.APIKeyRepository
	key *service.APIKey
}

func (r otokVideoKeyRepo) GetByID(context.Context, int64) (*service.APIKey, error) { return r.key, nil }

func TestOtokVideoRecheckGuard(t *testing.T) {
	h, slots, bindings, u := newGrokMediaSlotHandler(t, false, false)
	c, _ := grokMediaSlotContext(t.Context(), false)
	key, _ := middleware.GetAPIKeyFromContext(c)
	key.Status, key.User.Status, key.Group.Status = service.StatusActive, service.StatusActive, service.StatusActive
	h.apiKeyService = service.NewAPIKeyService(otokVideoKeyRepo{key: key}, nil, nil, nil, nil, nil, &config.Config{})
	task := otokVideoTask{user: 10, key: 20, group: 24, account: 1, id: "task", platform: service.PlatformGrok, created: service.GrokVideoPendingCreatedAtNow(), origin: service.HashUsageRequestPayload(nil)}
	pending := service.GrokVideoPendingBilling{CreatedAt: task.created, Model: "grok-imagine-video"}
	require.NoError(t, h.gatewayService.StoreGrokVideoPendingBilling(t.Context(), "task", 10, 20, pending))
	bindings.owner = 2
	require.False(t, h.otokCheckVideo(task))
	bindings.owner = 1
	key.Group.SubscriptionType = service.SubscriptionTypeSubscription
	require.False(t, h.otokCheckVideo(task))
	key.Group.SubscriptionType = ""
	require.False(t, h.otokCheckVideo(task))
	require.Zero(t, u.calls)
	pending.OtokUseCreatedAt = true
	require.NoError(t, h.gatewayService.StoreGrokVideoPendingBilling(t.Context(), "task", 10, 20, pending))
	u.call = func(r *http.Request, id int64) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, int64(1), id)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"status":"pending"}`))}, nil
	}
	require.False(t, h.otokCheckVideo(task))
	require.Equal(t, 1, u.calls)
	require.Empty(t, bindings.billed)
	slots.assertReleased(t)
}
