//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type otokResponsesInterruptedReader struct {
	cancel context.CancelFunc
	done   bool
	sent   bool
}

func (u *otokResponsesInterruptedReader) Read(p []byte) (int, error) {
	if u.sent {
		return 0, io.EOF
	}
	u.sent = true
	u.cancel()
	if !u.done {
		return 0, context.Canceled
	}
	return copy(p, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"status\":\"completed\",\"usage\":{\"input_tokens\":42,\"output_tokens\":13}}}\n\n"), nil
}

type otokResponsesGoneWriter struct {
	gin.ResponseWriter
	ctx context.Context
}

func (w otokResponsesGoneWriter) Write(p []byte) (int, error) {
	if w.ctx.Err() != nil {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseWriter.Write(p)
}

// 客户端断开后，读到完整用量时只记最终值，传输中断时只记一次已收值。
func TestOtokResponsesPartialHandler(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"native", "pass"} {
		for _, phase := range []string{"interrupted", "done", "disabled", "no_usage"} {
			t.Run(mode+"_"+phase, func(t *testing.T) {
				t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
				if phase == "disabled" {
					t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "0")
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"
				const partial = "data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_test\",\"usage\":{\"input_tokens\":42,\"output_tokens\":3}}}\n\n"
				reader := &otokResponsesInterruptedReader{cancel: cancel, done: phase == "done"}
				frames := delta
				if phase != "no_usage" {
					frames += partial
				}
				stream := io.MultiReader(strings.NewReader(frames), reader)
				upstream := &openAIPassthroughKeepaliveUpstream{responses: []*http.Response{{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(stream)}}}
				cfg := &config.Config{RunMode: config.RunModeSimple}
				cfg.Default.RateMultiplier = 1
				accounts := []service.Account{{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"api_key": "local-test", "base_url": "https://api.openai.com"}, Extra: map[string]any{"openai_passthrough": mode == "pass"}}}
				repo := &compositePoolUsageLogRepo{}
				billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
				t.Cleanup(billing.Stop)
				gateway := service.NewOpenAIGatewayService(openAIImagesFailoverAccountRepo{accounts: accounts}, repo, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
				h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
				c, _, _ := newOpenAIPassthroughKeepaliveContext(t)
				c.Request = c.Request.WithContext(ctx)
				c.Request.URL.Path = "/v1/responses"
				c.Writer = otokResponsesGoneWriter{c.Writer, ctx}
				h.Responses(c)
				require.True(t, reader.sent)
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.Equal(t, []int64{1}, upstream.callIDs())
				logs := repo.snapshot()
				if phase == "disabled" || phase == "no_usage" {
					require.Empty(t, logs)
					return
				}
				require.Len(t, logs, 1)
				require.Equal(t, 42, logs[0].InputTokens)
				want := 3
				if phase == "done" {
					want = 13
				}
				require.Equal(t, want, logs[0].OutputTokens)
			})
		}
	}
}
