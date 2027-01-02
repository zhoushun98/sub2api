//go:build unit

package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const otokGeminiInteractionChunk = "data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"int_a\",\"status\":\"completed\",\"usage\":{\"total_input_tokens\":10,\"total_output_tokens\":5}}}\n\n"

func otokGeminiRun(s *GeminiMessagesCompatService, c *gin.Context, account *Account, mode string, stream bool) (*ForwardResult, error) {
	ctx := c.Request.Context()
	model := "gemini-3-flash-preview"
	chat := []byte(fmt.Sprintf(`{"model":"%s","max_tokens":20,"stream":%t,"messages":[{"role":"user","content":"hi"}]}`, model, stream))
	input := []byte(fmt.Sprintf(`{"model":"%s","input":"hi","stream":%t}`, model, stream))
	switch mode {
	case "messages":
		return s.Forward(ctx, c, account, chat)
	case "chat":
		return s.ForwardAsChatCompletions(ctx, c, account, chat)
	case "responses":
		return s.ForwardAsResponses(ctx, c, account, input)
	case "interactions":
		r, _, err := s.ForwardInteractions(ctx, c, account, model, stream, input)
		return r, err
	default:
		action := "generateContent"
		if stream {
			action = "streamGenerateContent"
		}
		return s.ForwardNative(ctx, c, account, model, action, stream, []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
	}
}

func TestOtokGeminiDetachedInference(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"messages", "chat", "responses", "native", "interactions"} {
		for _, acct := range []*Account{geminiVertexAPIKeyTestAccount("project"), newGemini5MDTestAccount()} {
			t.Run(mode+"/"+acct.Type, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx, policy := WithNonStreamDisconnectDrain(ctx, 1800*time.Second)
				defer policy.Stop()
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+mode, nil)
				orig := c.Writer
				svc, stub := newGeminiVertexAPIKeyTestService()
				payload := geminiVertexAPIKeyTestResponse
				if mode == "interactions" {
					payload = `{"id":"int_a","status":"completed","usage":{"total_input_tokens":10,"total_output_tokens":5}}`
				}
				var observed bool
				stub.response.Body = &geminiAbortingStreamBody{data: bytes.NewReader([]byte(payload)), abortErr: io.EOF, onAbort: func() { cancel(); observed = stub.lastReq.Context().Err() == nil }}
				result, err := otokGeminiRun(svc, c, acct, mode, false)
				require.NoError(t, err)
				require.True(t, observed)
				require.Equal(t, HTTPUpstreamProfileLongStream, HTTPUpstreamProfileFromContext(stub.lastReq.Context()))
				require.Equal(t, 1, stub.calls)
				require.Same(t, orig, c.Writer)
				require.NotNil(t, result)
				require.Equal(t, 10, result.Usage.InputTokens)
				require.Equal(t, 5, result.Usage.OutputTokens)
				require.True(t, result.ClientDisconnect)
			})
		}
	}
}

func TestOtokGeminiReadInterrupted(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	for _, mode := range []string{"messages", "chat", "responses", "native", "interactions"} {
		for _, kind := range []string{"observed", "empty", "failure", "disabled", "malformed", "failed_disconnect"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				if kind == "disabled" {
					t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "0")
				}
				data := geminiAbortFinalChunk
				if mode == "interactions" {
					data = otokGeminiInteractionChunk
				}
				if kind == "empty" {
					data = geminiAbortTextChunk
				}
				if kind == "malformed" {
					data = strings.TrimSuffix(data, "}\n\n") + "\n\n"
				}
				if kind == "failure" || kind == "failed_disconnect" {
					data += "data: {\"error\":{\"code\":503,\"status\":\"UNAVAILABLE\"}}\n\n"
				}
				svc, c, _ := newGeminiAbortingStreamService(t, "/v1/"+mode, nil, data, kind == "failed_disconnect")
				result, err := otokGeminiRun(svc, c, newGemini5MDTestAccount(), mode, true)
				if kind == "failed_disconnect" {
					require.ErrorIs(t, err, context.Canceled)
					require.Nil(t, result)
					return
				}
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				if kind != "observed" {
					require.Nil(t, result)
					return
				}
				require.NotNil(t, result)
				require.Equal(t, 10, result.Usage.InputTokens)
				require.Equal(t, 5, result.Usage.OutputTokens)
				require.False(t, result.ClientDisconnect)
				require.Zero(t, result.ImageCount)
			})
		}
	}
}

func TestOtokGeminiWriteFailureKeepsReading(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	for _, mode := range []string{"messages", "chat", "responses", "native", "interactions"} {
		for _, kind := range []string{"complete", "failed", "empty"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				c, _ := gin.CreateTestContext(&geminiFailingResponseWriter{header: http.Header{}})
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+mode, nil)
				svc, stub := newGeminiVertexAPIKeyTestService()
				data := geminiAbortTextChunk + geminiAbortFinalChunk
				if mode == "interactions" {
					data = otokGeminiInteractionChunk
				}
				if kind == "failed" {
					data += "data: {\"error\":{\"code\":503,\"status\":\"UNAVAILABLE\"}}\n\n"
				} else if kind == "empty" {
					data = geminiAbortTextChunk
				}
				stub.response.Header.Set("Content-Type", "text/event-stream")
				stub.response.Body = io.NopCloser(strings.NewReader(data))
				r, err := otokGeminiRun(svc, c, newGemini5MDTestAccount(), mode, true)
				require.Equal(t, 1, stub.calls)
				require.NoError(t, c.Request.Context().Err())
				if kind != "complete" {
					require.ErrorIs(t, err, context.Canceled)
					require.Nil(t, r)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, r)
				require.True(t, r.ClientDisconnect)
				require.Equal(t, 5, r.Usage.OutputTokens)
			})
		}
	}
}

func TestOtokGeminiShadowImageAbort(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "0")
	t.Setenv("OTOK_BILLING_AUDIT_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	data, _, _ := strings.Cut(geminiAbortImageChunk, ",\"usageMetadata\"")
	for _, mode := range []string{"chat", "responses"} {
		t.Run(mode, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, finish := OtokWatchBilling(parent, "/v1/responses")
			defer finish()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
			svc, stub := newGeminiVertexAPIKeyTestService()
			stub.response.Body = &geminiAbortingStreamBody{data: bytes.NewReader([]byte(data + "}\n\n")), abortErr: io.ErrUnexpectedEOF, onAbort: cancel}
			var result *ForwardResult
			var err error
			acct := geminiVertexAPIKeyTestAccount("project")
			if mode == "chat" {
				result, err = svc.ForwardAsChatCompletions(ctx, c, acct, []byte(`{"model":"gemini-3-pro-image","stream":true,"messages":[{"role":"user","content":"draw"}]}`))
			} else {
				result, err = svc.ForwardAsResponses(ctx, c, acct, []byte(`{"model":"gemini-3-pro-image","stream":true,"input":"draw"}`))
			}
			require.Error(t, err)
			require.Nil(t, result)
			require.Nil(t, geminiImageOutputCounterFromContext(c))
			require.Equal(t, 1, stub.calls)
		})
	}
}

func TestOtokGeminiNoImageAfterBrokenPipe(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	c, _ := gin.CreateTestContext(&geminiFailingResponseWriter{header: http.Header{}})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3-pro-image:streamGenerateContent", nil)
	svc, stub := newGeminiVertexAPIKeyTestService()
	stub.response.Body = io.NopCloser(strings.NewReader(geminiAbortTextChunk + geminiAbortImageChunk))
	result, err := svc.ForwardNative(c.Request.Context(), c, newGemini5MDTestAccount(), "gemini-3-pro-image", "streamGenerateContent", true, []byte(`{"contents":[{"role":"user","parts":[{"text":"draw"}]}]}`))
	require.NoError(t, err)
	require.True(t, result.ClientDisconnect)
	require.Zero(t, result.ImageCount)
	require.Zero(t, result.Usage.OutputTokens)
	require.False(t, result.ImageEndpoint)
}

func TestOtokGeminiCanceledBeforeHeaders(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	for _, mode := range []string{"messages", "chat", "responses", "native", "interactions"} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", mode, enabled), func(t *testing.T) {
				t.Setenv("OTOK_DRAIN_ENABLED", fmt.Sprint(enabled))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+mode, nil)
				stub := &gemini5MDFixUpstreamStub{respond: func(_ int, req *http.Request, _ []byte) *http.Response {
					cancel()
					require.Equal(t, enabled, req.Context().Err() == nil)
					data := geminiAbortFinalChunk
					if mode == "interactions" {
						data = otokGeminiInteractionChunk
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))}
				}}
				svc := newGemini5MDTestService(stub, nil)
				result, err := otokGeminiRun(svc, c, newGemini5MDTestAccount(), mode, true)
				require.NoError(t, err)
				require.Len(t, stub.capturedURLs, 1)
				if enabled {
					require.True(t, result.ClientDisconnect)
					require.Equal(t, 5, result.Usage.OutputTokens)
					require.Empty(t, rec.Body.String())
				}
			})
		}
	}
}

func TestOtokGeminiCanceledBeforeSend(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	svc, stub := newGeminiVertexAPIKeyTestService()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1beta/interactions", nil)
	result, err := otokGeminiRun(svc, c, newGemini5MDTestAccount(), "interactions", true)
	require.Error(t, err)
	require.Nil(t, result)
	require.Zero(t, stub.calls)
}

func TestOtokGeminiBufferedPartial(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	body := &geminiAbortingStreamBody{data: bytes.NewReader([]byte(geminiAbortFinalChunk)), abortErr: io.ErrUnexpectedEOF}
	_, usage, err := collectGeminiSSE(nil, body, false)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NotNil(t, usage)
	require.Equal(t, 10, usage.InputTokens)
	require.Equal(t, 5, usage.OutputTokens)
}

func TestOtokGeminiJSONTailError(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	for _, mode := range []string{"native", "messages", "interactions", "chat", "responses"} {
		for _, kind := range []string{"complete", "truncated", "failed", "disabled"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+mode, nil)
				svc, stub := newGeminiVertexAPIKeyTestService()
				body := geminiVertexAPIKeyTestResponse
				if mode == "interactions" {
					body = `{"status":"completed","usage":{"total_input_tokens":10,"total_output_tokens":5}}`
				}
				switch kind {
				case "truncated":
					body = body[:len(body)-1]
				case "failed":
					body = body[:len(body)-1] + `,"error":{"code":503,"status":"UNAVAILABLE"}}`
				case "disabled":
					t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "0")
				}
				stub.response.Body = &geminiAbortingStreamBody{data: bytes.NewReader([]byte(body)), abortErr: io.ErrUnexpectedEOF}
				result, err := otokGeminiRun(svc, c, newGemini5MDTestAccount(), mode, false)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.Equal(t, 1, stub.calls)
				if kind != "complete" {
					require.Nil(t, result)
					return
				}
				require.NotNil(t, result)
				require.Equal(t, 10, result.Usage.InputTokens)
				require.Equal(t, 5, result.Usage.OutputTokens)
				require.False(t, result.Stream)
			})
		}
	}
}
