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
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type otokClaudeTime struct {
	cancel  context.CancelFunc
	elapsed time.Duration
	calls   int
}

func (u *otokClaudeTime) DoWithTLS(req *http.Request, p string, a int64, n int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, p, a, n)
}
func (u *otokClaudeTime) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	ctx, release := pkghttputil.NewUpstreamAttemptContext(req.Context(), 180*time.Second)
	defer release()
	u.calls++
	start := time.Now()
	u.cancel()
	select {
	case <-ctx.Done():
	case <-time.After(2000 * time.Second):
	}
	u.elapsed = time.Since(start)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
}
func TestOtokClaudeBridgeClientDrain(t *testing.T) {
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name     string
		expected int
	}{
		{"passthrough", 1800}, {"chat", 1800}, {"responses", 1800}, {"bedrock", 180}, {"antigravity-claude", 180}, {"antigravity-compat", 180},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx, drain := WithNonStreamDisconnectDrain(parent, 1800*time.Second)
				defer drain.Stop()
				up := &otokClaudeTime{cancel: cancel}
				cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
				svc := &GatewayService{cfg: cfg, httpUpstream: up, rateLimitService: &RateLimitService{cfg: cfg, accountRepo: &bedrockErrorRepoStub{}}}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				model := "claude-sonnet-4-5"
				body := []byte(`{"model":"claude-sonnet-4-5","stream":false,"messages":[{"role":"user","content":"hi"}],"max_tokens":123}`)
				if tc.name == "responses" {
					body = []byte(`{"model":"claude-sonnet-4-5","stream":false,"input":"hi"}`)
				}
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+tc.name, strings.NewReader(string(body))).WithContext(ctx)
				acc := newAnthropicAPIKeyAccountForTest()
				var err error
				switch tc.name {
				case "passthrough":
					_, err = svc.forwardAnthropicAPIKeyPassthrough(ctx, c, acc, body, model, model, false, time.Now())
				case "chat":
					_, err = svc.ForwardAsChatCompletions(ctx, c, acc, body, nil)
				case "responses":
					_, err = svc.ForwardAsResponses(ctx, c, acc, body, nil)
				case "bedrock":
					_, err = svc.forwardBedrock(ctx, c, newBedrockErrorTestAccount(), &ParsedRequest{Model: model, Body: NewRequestBodyRef(body)}, time.Now())
				case "antigravity-claude":
					_, err = newAntigravityCompatService(cfg.Gateway, up).Forward(ctx, c, newAntigravityCompatAccount(AccountTypeOAuth), body, false)
				case "antigravity-compat":
					_, err = newAntigravityCompatService(cfg.Gateway, up).ForwardAsChatCompletions(ctx, c, newAntigravityCompatAccount(AccountTypeOAuth), body, nil)
				}
				require.Equal(t, 1, up.calls, "err=%v", err)
				t.Logf("下游 stream=false，配置断开等待 1800s，当前上游请求实际取消时间 %v", up.elapsed)
				require.Equal(t, time.Duration(tc.expected)*time.Second, up.elapsed)
			})
		})
	}
}
func TestOtokClaudeTrailingSSEUsage(t *testing.T) {
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	gin.SetMode(gin.TestMode)
	for _, tail := range []string{"error", "eof", "unterminated", "terminated"} {
		t.Run(tail, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			sse := "event: message_start\ndata: " + `{"type":"message_start","message":{"usage":{"input_tokens":22}}}` + "\n\n"
			switch tail {
			case "error":
				sse += "event: error\ndata: " + `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}` + "\n\n"
			case "unterminated", "terminated":
				sse += "event: message_delta\ndata: " + `{"type":"message_delta","usage":{"output_tokens":42},"delta":{"stop_reason":"end_turn"}}` + "\n"
				if tail == "terminated" {
					sse += "\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
				}
			}
			svc := &GatewayService{cfg: &config.Config{}, rateLimitService: &RateLimitService{}}
			result, err := svc.handleStreamingResponse(c.Request.Context(), &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))}, c, newAnthropicAPIKeyAccountForTest(), time.Now(), "claude", "claude", false)
			if tail == "error" {
				require.Nil(t, result)
				t.Logf("先收到 message_start 输入 22，再收到 event:error，结果为空 %t，错误 %v", result == nil, err)
				return
			}
			require.NotNil(t, result)
			require.Equal(t, 22, result.usage.InputTokens)
			t.Logf("输入 %d 输出 %d，错误 %v", result.usage.InputTokens, result.usage.OutputTokens, err)
			if tail == "unterminated" {
				require.Error(t, err)
			}
			if tail == "terminated" || tail == "unterminated" {
				require.Equal(t, 42, result.usage.OutputTokens)
			} else {
				require.Equal(t, 0, result.usage.OutputTokens)
			}
		})
	}
}
