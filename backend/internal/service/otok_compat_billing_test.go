//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const otokCompatProgress = `data: {"type":"response.in_progress","response":{"id":"resp_1","usage":{"input_tokens":42,"output_tokens":3,"input_tokens_details":{"cached_tokens":10}}}}` + "\n\n"

func otokCompatSSE(t *testing.T, data string, end error, canceled bool) (*gin.Context, *http.Response) {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if canceled {
		cancel()
	}
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", nil)
	var r io.Reader = strings.NewReader(data)
	if end != nil {
		r = io.MultiReader(r, iotest.ErrReader(end))
	}
	return c, &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"req_1"}}, Body: io.NopCloser(r)}
}

func otokCompatConvert(t *testing.T, path string, c *gin.Context, resp *http.Response) (*OpenAIForwardResult, error) {
	t.Helper()
	s := &OpenAIGatewayService{}
	a := &Account{ID: 1, Platform: PlatformGrok, Type: AccountTypeOAuth}
	switch path {
	case "messages":
		return s.handleAnthropicBufferedStreamingResponse(resp, c, a, "public", "bill", "grok-4.7", time.Now())
	case "messages-stream":
		return s.handleAnthropicStreamingResponse(resp, c, a, "public", "bill", "grok-4.7", time.Now())
	case "chat":
		return s.handleChatBufferedStreamingResponse(resp, c, a, "public", "bill", "grok-4.7", time.Now())
	case "chat-stream":
		return s.handleChatStreamingResponse(resp, c, a, "public", "bill", "grok-4.7", time.Now(), 10)
	default:
		t.Fatalf("未定义测试路径 %s", path)
		return nil, nil
	}
}

func TestOtokCompatResponsesTerminalUsage(t *testing.T) {
	for _, path := range []string{"messages", "messages-stream", "chat", "chat-stream"} {
		for _, tc := range []struct {
			name                  string
			usage                 string
			input, output, cached int
		}{
			{"placeholder", `{"input_tokens":0,"output_tokens":0}`, 0, 0, 0},
			{"downward", `{"input_tokens":42,"output_tokens":1}`, 42, 1, 0},
			{"separate_reasoning", `{"input_tokens":42,"output_tokens":3,"total_tokens":52,"output_tokens_details":{"reasoning_tokens":7}}`, 42, 10, 0},
			{"disabled", `{"input_tokens":42,"output_tokens":3,"total_tokens":52,"output_tokens_details":{"reasoning_tokens":7}}`, 42, 3, 0},
			{"included_reasoning", `{"input_tokens":42,"output_tokens":10,"total_tokens":52,"output_tokens_details":{"reasoning_tokens":7}}`, 42, 10, 0},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", map[bool]string{true: "0", false: "1"}[tc.name == "disabled"])
				data := otokCompatProgress + `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":` + tc.usage + `}}` + "\n\n"
				c, resp := otokCompatSSE(t, data, nil, false)
				res, err := otokCompatConvert(t, path, c, resp)
				if path == "chat" && tc.name == "placeholder" {
					// Grok 非流式 Chat 明确要求可计费终帧。零值时保留原有换号，不能提交本次进度。
					var failover *UpstreamFailoverError
					require.ErrorAs(t, err, &failover)
					require.Nil(t, res)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, res)
				require.Equal(t, OpenAIUsage{InputTokens: tc.input, OutputTokens: tc.output, CacheReadInputTokens: tc.cached}, res.Usage)
			})
		}
	}
}

func TestOtokCompatBufferedErrors(t *testing.T) {
	for _, path := range []string{"messages", "chat"} {
		for _, tc := range []struct {
			name                                string
			data                                string
			end                                 error
			canceled, enabled, billed, failover bool
		}{
			{"cancel", otokCompatProgress, context.Canceled, true, true, true, false},
			{"eof", otokCompatProgress, nil, false, true, true, false},
			{"cross_response", otokCompatProgress + "data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_2\",\"usage\":{\"output_tokens\":9}}}\n\n", nil, false, true, false, false},
			{"explicit_error", otokCompatProgress + "data: {\"type\":\"error\",\"error\":{\"message\":\"rejected\"}}\n\n", nil, false, true, false, false},
			{"done_without_terminal", otokCompatProgress + "data: [DONE]\n\n", nil, false, true, false, false},
			// v0.2.33 起 Messages 和 Chat 一样，出字前读错交给上游换号，换号的尝试不能结算。
			{"read_failure", otokCompatProgress, io.ErrUnexpectedEOF, false, true, false, true},
			{"disabled", otokCompatProgress, context.Canceled, true, false, false, false},
			{"no_counter", `data: {"type":"ping","usage":{"input_tokens":50}}` + "\n\n", context.Canceled, true, true, false, false},
			{"invalid", `data: {"type":"response.in_progress","usage":{"input_tokens":50`, context.Canceled, true, true, false, false},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", map[bool]string{true: "1", false: "0"}[tc.enabled])
				c, resp := otokCompatSSE(t, tc.data, tc.end, tc.canceled)
				res, err := otokCompatConvert(t, path, c, resp)
				require.Error(t, err)
				var fo *UpstreamFailoverError
				require.Equal(t, tc.failover, errors.As(err, &fo))
				if !tc.billed {
					require.Nil(t, res)
					return
				}
				if tc.end != nil {
					require.ErrorIs(t, err, tc.end)
				}
				require.NotNil(t, res)
				require.Equal(t, OpenAIUsage{InputTokens: 42, OutputTokens: 3, CacheReadInputTokens: 10}, res.Usage)
				require.Equal(t, "req_1", res.RequestID)
				require.Equal(t, "bill", res.BillingModel)
				require.Equal(t, "grok-4.7", res.UpstreamModel)
				require.Equal(t, tc.canceled, res.ClientDisconnect)
				require.False(t, res.Stream)
			})
		}
	}
}

func TestOtokCompatRawAndFallbackChat(t *testing.T) {
	for _, path := range []string{"raw", "messages", "responses"} {
		for _, tc := range []struct {
			name     string
			tail     string
			expected int
			disabled bool
		}{
			{"placeholder", `{"prompt_tokens":0,"completion_tokens":0}`, 0, false},
			{"disabled", `{"prompt_tokens":0,"completion_tokens":0}`, 0, true},
			{"downward", `{"prompt_tokens":42,"completion_tokens":1}`, 1, false},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", map[bool]string{true: "0", false: "1"}[tc.disabled])
				data := `data: {"choices":[{"index":0,"delta":{"content":"X"}}],"usage":{"prompt_tokens":42,"completion_tokens":3}}` + "\n\n" +
					`data: {"choices":[],"usage":` + tc.tail + `}` + "\n\ndata: [DONE]\n\n"
				c, resp := otokCompatSSE(t, data, nil, false)
				s := &OpenAIGatewayService{}
				a := &Account{ID: 1, Platform: PlatformDeepseek, Type: AccountTypeAPIKey}
				var res *OpenAIForwardResult
				var err error
				switch path {
				case "raw":
					res, err = s.streamRawChatCompletions(c, resp, a, "ds", "ds", "ds", nil, nil, time.Now(), 10)
				case "messages":
					res, err = s.streamChatCompletionsAsAnthropic(c, resp, a, "ds", "ds", "ds", nil, nil, time.Now())
				case "responses":
					res, err = s.streamChatCompletionsAsResponses(c, resp, a, "ds", nil, nil, false, nil, "ds", "ds", nil, nil, time.Now())
				}
				require.NoError(t, err)
				require.NotNil(t, res)
				require.Equal(t, tc.expected, res.Usage.OutputTokens)
			})
		}
	}
}

func TestOtokCompatNativeAnthropicIdle(t *testing.T) {
	for _, path := range []string{"chat", "responses"} {
		t.Run(path, func(t *testing.T) {
			t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
			c, resp := otokCompatSSE(t, `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":42,"output_tokens":3,"cache_read_input_tokens":8}}}

`, errAnthropicNativeStreamIdle, false)
			var res *OpenAIForwardResult
			var err error
			s := &OpenAIGatewayService{}
			effort := "high"
			if path == "chat" {
				res, err = s.handleCCBufferedFromNativeAnthropic(resp, c, "public", "bill", "claude", &effort, time.Now())
			} else {
				res, err = s.handleResponsesBufferedFromNativeAnthropic(resp, c, "public", "bill", "claude", &effort, time.Now(), apicompat.ResponsesClientToolMapping{})
			}
			require.ErrorContains(t, err, "stream data interval timeout")
			require.NotNil(t, res)
			require.Equal(t, 50, res.Usage.InputTokens)
			require.Equal(t, 8, res.Usage.CacheReadInputTokens)
			require.Equal(t, 3, res.Usage.OutputTokens)
			require.Equal(t, "/v1/messages", res.UpstreamEndpoint)
			require.Equal(t, &effort, res.ReasoningEffort)
		})
	}
}

func TestOtokCompatNativeMessagesDrain(t *testing.T) {
	for _, enabled := range []string{"1", "0"} {
		t.Run(enabled, func(t *testing.T) {
			t.Setenv("OTOK_DRAIN_ENABLED", enabled)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body := []byte(`{"model":"k3","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hi"}]}`)
			up := &httpUpstreamRecorder{resp: nativeAnthropicBufferedResponse()}
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: up}
			c := adaptiveProtocolTestContext("/v1/messages", body)
			c.Request = c.Request.WithContext(ctx)
			_, err := s.ForwardAsAnthropic(ctx, c, nativeAnthropicTestAccount(), body, "", "")
			require.NoError(t, err)
			cancel()
			require.NotNil(t, up.lastReq)
			require.Equal(t, enabled == "0", errors.Is(up.lastReq.Context().Err(), context.Canceled))
		})
	}
}
