//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type otokDrainProbeUpstream struct {
	httpUpstreamRecorder
	finalAt int
	partial bool
	calls   int
}

type otokClientGoneAtMinute struct {
	gin.ResponseWriter
	ctx context.Context
}

func (w otokClientGoneAtMinute) Write(p []byte) (int, error) {
	if w.ctx.Err() != nil {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseWriter.Write(p)
}

func (up *otokDrainProbeUpstream) Do(r *http.Request, proxy string, id int64, n int) (*http.Response, error) {
	up.calls++
	_ = r.Body.Close()
	ctx, release := httputil.NewUpstreamAttemptContext(OtokUpstreamRoute(r), 180*time.Second)
	in, out := io.Pipe()
	go func() {
		defer release()
		defer func() { _ = out.Close() }()
		start := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n"
		if _, err := io.WriteString(out, start); err != nil {
			return
		}
		if up.partial {
			if _, err := io.WriteString(out, "data: {\"type\":\"response.in_progress\",\"response\":{\"usage\":{\"input_tokens\":42,\"output_tokens\":3}}}\n\n"); err != nil {
				return
			}
		}
		tick := time.NewTicker(7 * time.Second)
		defer tick.Stop()
		finish := time.NewTimer(time.Duration(up.finalAt) * time.Second)
		defer finish.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = out.CloseWithError(ctx.Err())
				return
			case <-tick.C:
				if _, err := io.WriteString(out, "event: ping\ndata: {\"type\":\"ping\",\"cost\":0.1}\n\n"); err != nil {
					return
				}
			case <-finish.C:
				_, _ = io.WriteString(out, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_local\",\"status\":\"completed\",\"usage\":{\"input_tokens\":42,\"output_tokens\":13}}}\n\n")
				return
			}
		}
	}()
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: in}, nil
}

// 复现第 60 秒断开、上游持续发 ping、真实计量在第 241 秒返回的情形。
// 走完整 Grok 转发和实际出站路由判断，不调整流空闲上限。
func TestOtokDrainGrokForward(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name          string
		end           int
		progress      bool
		extension     string
		gotAt, output int
	}{
		{"before_limit", 239, false, "", 239, 13},
		{"ping_only", 241, false, "", 240, 0},
		{"last_progress", 241, true, "", 240, 3},
		{"terminal_wins", 215, true, "", 215, 13},
		{"extended", 241, true, "600", 241, 13},
		{"hard_limit", 661, true, "600", 660, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTOK_DRAIN_EXTENDED_SECONDS", tc.extension)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				parent, cancel := context.WithCancel(context.WithValue(context.Background(), ctxkey.Platform, PlatformGrok))
				defer cancel()
				ctx, finish := OtokWatchBilling(parent, "/v1/responses")
				defer finish()
				OtokSelectAccount(ctx, 12, 1)
				time.AfterFunc(time.Minute, cancel)
				up := &otokDrainProbeUpstream{finalAt: tc.end, partial: tc.progress}
				cfg := &config.Config{}
				cfg.Gateway.StreamDataIntervalTimeout = 180
				cfg.Gateway.StreamKeepaliveInterval = 10
				svc := &OpenAIGatewayService{httpUpstream: up, cfg: cfg}
				acct := &Account{ID: 1, Platform: PlatformGrok, Type: AccountTypeAPIKey, Concurrency: 1, Credentials: map[string]any{"base_url": "https://grok.example.test/v1", "api_key": "local-test"}}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				body := "{\"model\":\"grok-4.7\",\"input\":\"hello\",\"stream\":true}"
				c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
				c.Writer = otokClientGoneAtMinute{c.Writer, ctx}
				got, err := svc.Forward(ctx, c, acct, []byte(body))
				require.Equal(t, 1, up.calls)
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.Equal(t, time.Duration(tc.gotAt)*time.Second, time.Since(start))
				if tc.output == 13 {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, context.Canceled)
				}
				if tc.output == 0 {
					require.Nil(t, got)
					return
				}
				require.NotNil(t, got)
				require.Equal(t, 42, got.Usage.InputTokens)
				require.Equal(t, tc.output, got.Usage.OutputTokens)
			})
		})
	}
}
