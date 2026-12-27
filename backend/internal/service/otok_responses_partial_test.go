//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	otokResponsesDelta    = `data: {"type":"response.output_text.delta","delta":"hi"}` + "\n\n"
	otokResponsesProgress = `data: {"type":"response.in_progress","response":{"id":"resp_1","usage":{"input_tokens":42,"output_tokens":3,"input_tokens_details":{"cached_tokens":12,"cache_write_tokens":7,"cache_write_tokens_details":{"ttl_30m_tokens":5,"ttl_12h_tokens":2}}}}}` + "\n\n"
	otokResponsesDone     = `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":45,"output_tokens":13}}}` + "\n\n"
	otokResponsesEmpty    = `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":0,"output_tokens":0}}}` + "\n\n"
	otokResponsesFailed   = `data: {"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"message":"invalid input","type":"invalid_request_error"}}}` + "\n\n"
)

func otokForwardResponses(t *testing.T, mode string, stream bool, contents string, abort error, cyber bool) (*OpenAIForwardResult, error) {
	t.Helper()
	model, platform := "gpt-5.2", PlatformOpenAI
	if mode == "grok" {
		model, platform = "grok-4.7", PlatformGrok
	}
	body := fmt.Sprintf(`{"model":%q,"stream":%t,"input":"hi","reasoning":{"effort":"high"}}`, model, stream)
	ctx := context.Background()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
	if cyber {
		MarkOpsCyberPolicy(c, CyberPolicyMark{})
	}
	var r io.Reader = strings.NewReader(contents)
	if abort != nil {
		r = io.MultiReader(r, passthroughErrReadCloser{err: abort})
	}
	rec := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"test-request"}}, Body: io.NopCloser(r)}}
	svc := &OpenAIGatewayService{httpUpstream: rec, cfg: &config.Config{}}
	acct := &Account{ID: 1, Platform: platform, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"api_key": "local-test", "base_url": "https://api.openai.com"}, Extra: map[string]any{"openai_passthrough": mode == "passthrough"}}
	got, err := svc.Forward(ctx, c, acct, []byte(body))
	require.Len(t, rec.requests, 1)
	return got, err
}

func TestOtokResponsesPartial(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const progress = otokResponsesDelta + otokResponsesProgress
	for _, mode := range []string{"native", "passthrough", "grok"} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stream=%t", mode, stream), func(t *testing.T) {
				t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
				got, err := otokForwardResponses(t, mode, stream, progress, context.Canceled, false)
				require.ErrorIs(t, err, context.Canceled)
				require.NotNil(t, got)
				require.Equal(t, 42, got.Usage.InputTokens)
				require.Equal(t, 3, got.Usage.OutputTokens)
				require.Equal(t, 12, got.Usage.CacheReadInputTokens)
				require.Equal(t, 7, got.Usage.CacheCreationInputTokens)
				require.Equal(t, 5, got.Usage.CacheCreation30mInputTokens)
				require.Equal(t, 2, got.Usage.CacheCreation12hInputTokens)
				require.Equal(t, "resp_1", got.ResponseID)
				require.Equal(t, "test-request", got.RequestID)
				require.Equal(t, stream, got.Stream)
				complete, err := otokForwardResponses(t, mode, stream, progress+otokResponsesDone, nil, false)
				require.NoError(t, err)
				require.NotNil(t, complete)
				require.Equal(t, 45, complete.Usage.InputTokens)
				require.Equal(t, 13, complete.Usage.OutputTokens)
				require.Equal(t, complete.BillingModel, got.BillingModel)
				require.Equal(t, complete.Model, got.Model)
				require.Equal(t, complete.UpstreamModel, got.UpstreamModel)
				require.Equal(t, complete.ServiceTier, got.ServiceTier)
				require.Equal(t, complete.ReasoningEffort, got.ReasoningEffort)
				require.Equal(t, complete.UpstreamHeaders, got.UpstreamHeaders)
				require.Equal(t, complete.UpstreamEndpoint, got.UpstreamEndpoint)
				empty, err := otokForwardResponses(t, mode, stream, progress+otokResponsesEmpty, nil, false)
				require.NoError(t, err)
				if stream {
					require.Equal(t, got.Usage, empty.Usage)
				} else {
					require.Zero(t, empty.Usage)
				}
				for _, tc := range []struct {
					name, body string
					abort      error
					cyber      bool
				}{
					{"no_usage", otokResponsesDelta, context.Canceled, false},
					{"incomplete_json", otokResponsesDelta + `data: {"type":"response.in_progress","usage":{"input_tokens":16}`, io.ErrUnexpectedEOF, false},
					{"cyber", progress, context.Canceled, true},
					{"explicit_failure", progress + otokResponsesFailed, nil, false},
				} {
					t.Run(tc.name, func(t *testing.T) {
						got, err := otokForwardResponses(t, mode, stream, tc.body, tc.abort, tc.cyber)
						require.Error(t, err)
						require.Nil(t, got)
					})
				}
				t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "0")
				got, err = otokForwardResponses(t, mode, stream, progress, context.Canceled, false)
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, got)
			})
		}
	}
}

func TestOtokResponsesPartialGuards(t *testing.T) {
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	u := &openaiStreamingResult{usage: &OpenAIUsage{InputTokens: 12, OutputTokens: 4}}
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "0")
	shadow, done := OtokWatchBilling(c.Request.Context(), "/v1/responses")
	require.False(t, otokResponsesGone(shadow, c, true, u.usage))
	require.True(t, otokTrace(shadow).partial.Load())
	done()
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	for _, err := range []error{errors.New("conversion failed"), &UpstreamFailoverError{}, otokResponsesInterrupted(&UpstreamFailoverError{}, false, false), otokResponsesInterrupted(context.Canceled, true, true)} {
		var p otokResponsesPartial
		require.False(t, p.retain(context.Background(), c, err, u))
	}
	var p otokResponsesPartial
	require.True(t, p.retain(context.Background(), c, otokResponsesInterrupted(io.ErrUnexpectedEOF, true, false), u))
	got, err := p.finish(&OpenAIForwardResult{})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.True(t, got.ClientDisconnect)
}

func TestOtokResponsesPartialIdentity(t *testing.T) {
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	const first = `data: {"id":"event_a","type":"response.in_progress","item":{"id":"item_a"},"response":{"id":"resp_a","usage":{"input_tokens":42}}}` + "\n\n"
	const second = `data: {"id":"event_b","type":"response.in_progress","item":{"id":"item_b"},"response":{"id":"resp_b","usage":{"output_tokens":3}}}` + "\n\n"
	for _, mode := range []string{"native", "passthrough", "grok"} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stream=%t", mode, stream), func(t *testing.T) {
				mixed := otokResponsesDelta + first + second
				got, err := otokForwardResponses(t, mode, stream, mixed, context.Canceled, false)
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, got, "不同回复的输入和输出不能拼接")
				got, err = otokForwardResponses(t, mode, stream, strings.ReplaceAll(mixed, "resp_b", "resp_a"), context.Canceled, false)
				require.ErrorIs(t, err, context.Canceled)
				require.NotNil(t, got)
				require.Equal(t, "resp_a", got.ResponseID)
				require.Equal(t, 42, got.Usage.InputTokens)
				require.Equal(t, 3, got.Usage.OutputTokens)
			})
		}
	}
}

func TestOtokResponsesPartialBudget(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "0")
	t.Setenv("OTOK_BILLING_AUDIT_ENABLED", "0")
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	readErr := otokResponsesInterrupted(io.ErrUnexpectedEOF, false, false)
	off, finish := OtokWatchBilling(t.Context(), "/v1/responses")
	c.Request = c.Request.WithContext(off)
	body, err := svc.otokReadResponsesBody(io.MultiReader(strings.NewReader(otokResponsesProgress), passthroughErrReadCloser{err: io.ErrUnexpectedEOF}), c)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Empty(t, body)
	require.Nil(t, svc.otokPartialBuffered(c, []byte(otokResponsesProgress), readErr))
	require.Nil(t, upstreamResponseModelObserverFromContext(c))
	finish()
	t.Setenv("OTOK_BILLING_AUDIT_ENABLED", "1")
	shadow, finish := OtokWatchBilling(t.Context(), "/v1/responses")
	defer finish()
	c.Request = c.Request.WithContext(shadow)
	require.False(t, OtokPartialUsageEnabled(shadow))
	require.NotNil(t, svc.otokPartialBuffered(c, []byte(otokResponsesProgress), readErr))
	for _, tail := range []string{
		strings.Repeat(" ", otokPartialMaxBytes),
		strings.Repeat("\n", otokPartialMaxLines),
		strings.Repeat("data: {}\n\n", otokPartialMaxFrames),
	} {
		require.Nil(t, svc.otokPartialBuffered(c, []byte(otokResponsesProgress+tail), readErr))
	}
}
