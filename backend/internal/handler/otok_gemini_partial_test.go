//go:build unit

package handler

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type otokGeminiBrokenStream struct {
	service.HTTPUpstream
	calls int
	frame string
}

func (s *otokGeminiBrokenStream) Do(*http.Request, string, int64, int) (*http.Response, error) {
	s.calls++
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(io.MultiReader(strings.NewReader("data: "+s.frame+"\n\n"), iotest.ErrReader(io.ErrUnexpectedEOF))),
	}, nil
}

func TestOtokGeminiPartialChargedOnce(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	t.Setenv("OTOK_BILLING_ACCOUNT_IDS", "900")
	traced := func(handler gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) {
			defer otokWatchBilling(c, 30)()
			handler(c)
		}
	}
	for _, mode := range []string{"native", "interactions", "messages", "chat", "responses"} {
		t.Run(mode, func(t *testing.T) {
			env := newCachedBillingEnv(t, 500, 900)
			upstream := &otokGeminiBrokenStream{frame: `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5}}`}
			env.h.geminiCompatService = service.NewGeminiMessagesCompatService(&cachedBillingAccountRepo{accounts: env.accounts}, nil, nil, nil, nil, nil, upstream, nil, &config.Config{})
			switch mode {
			case "native":
				action := "/gemini-2.5-pro:streamGenerateContent"
				env.serve(http.MethodPost, "/v1beta/models"+action, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, gin.Params{{Key: "modelAction", Value: action}}, traced(env.h.GeminiV1BetaModels))
			case "interactions":
				upstream.frame = `{"event_type":"interaction.completed","interaction":{"id":"int_a","status":"completed","usage":{"total_input_tokens":10,"total_output_tokens":5}}}`
				env.serve(http.MethodPost, "/v1beta/interactions", `{"model":"gemini-2.5-pro","input":"hi","stream":true}`, nil, traced(env.h.GeminiV1BetaInteractions))
			case "messages":
				env.serve(http.MethodPost, "/v1/messages", `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":20}`, nil, traced(env.h.Messages))
			case "chat":
				env.serve(http.MethodPost, "/v1/chat/completions", `{"model":"gemini-2.5-pro","messages":[{"role":"user","content":"hi"}],"stream":true}`, nil, traced(env.h.ChatCompletions))
			case "responses":
				env.serve(http.MethodPost, "/v1/responses", `{"model":"gemini-2.5-pro","input":"hi","stream":true}`, nil, traced(env.h.Responses))
			}
			require.Equal(t, 1, upstream.calls)
			require.Len(t, env.waitForUsage(t, 1), 1)
			log := env.usage.first()
			require.Equal(t, 10, log.InputTokens)
			require.Equal(t, 5, log.OutputTokens)
			require.Equal(t, env.apiKey.ID, log.APIKeyID)
			require.InDelta(t, 10*cachedBillingInputPrice+5*0.00001, log.ActualCost, 1e-10)
		})
	}
}
