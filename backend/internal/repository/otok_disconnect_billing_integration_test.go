//go:build integration

package repository

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// 经实际 HTTP 转发、结算事务、去重表和使用日志验证断开后的计量。
func TestOtokDisconnectBillingEndToEnd(t *testing.T) {
	t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "100")
	defer gin.SetMode(gin.Mode())
	gin.SetMode(gin.TestMode)
	client := testEntClient(t)
	for _, phase := range []string{"partial", "terminal", "unknown", "shadow", "conflicting_ids"} {
		t.Run(phase, func(t *testing.T) {
			if phase == "shadow" {
				t.Setenv("OTOK_BILLING_ROLLOUT_PERCENT", "0")
			}
			var calls atomic.Int32
			id := uuid.NewString()
			// 结算会自行提交事务，不能用 testEntTx 回滚。按依赖逆序只清理本例创建的行。
			cleanup := func(query string, rowID int64) {
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_, err := integrationDB.ExecContext(ctx, query, rowID)
					require.NoError(t, err)
				})
			}
			user := mustCreateUser(t, client, &service.User{Email: id + "@example.com", PasswordHash: "hash", Balance: 100})
			cleanup("DELETE FROM users WHERE id=$1", user.ID)
			key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-test-" + id, Name: "test"})
			cleanup("DELETE FROM api_keys WHERE id=$1", key.ID)
			account := mustCreateAccount(t, client, &service.Account{Name: "test-" + id, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey})
			cleanup("DELETE FROM accounts WHERE id=$1", account.ID)
			cleanup("DELETE FROM usage_billing_dedup WHERE api_key_id=$1", key.ID)
			cleanup("DELETE FROM usage_logs WHERE api_key_id=$1", key.ID)
			clientCtx, cancel := context.WithCancel(context.WithValue(t.Context(), ctxkey.ClientRequestID, id))
			defer cancel()
			ctx, finish := service.OtokWatchBilling(clientCtx, "/v1/responses")
			defer finish()
			service.OtokSelectAccount(ctx, user.ID, account.ID)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				if phase != "terminal" {
					w.Header().Set("Content-Length", "50000")
				}
				_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
				_ = http.NewResponseController(w).Flush()
				select {
				case <-clientCtx.Done():
				case <-r.Context().Done():
					return
				case <-time.After(5 * time.Second):
					return
				}
				if phase != "unknown" {
					_, _ = io.WriteString(w, "data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_test\",\"usage\":{\"input_tokens\":4200,\"output_tokens\":300}}}\n\n")
				}
				if phase == "conflicting_ids" {
					_, _ = io.WriteString(w, "data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_other\",\"usage\":{\"output_tokens\":999}}}\n\n")
				}
				if phase == "terminal" {
					_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"status\":\"completed\",\"usage\":{\"input_tokens\":4200,\"output_tokens\":900}}}\n\n")
				}
			}))
			defer server.Close()
			cfg := &config.Config{}
			cfg.Default.RateMultiplier = 1
			cfg.Security.URLAllowlist.AllowPrivateHosts = true
			cfg.Security.URLAllowlist.AllowInsecureHTTP = true
			cfg.Gateway.StreamKeepaliveInterval = 1
			account.Credentials = map[string]any{"base_url": server.URL, "api_key": "local-test"}
			gateway := service.NewOpenAIGatewayService(nil, NewUsageLogRepository(client, integrationDB), NewUsageBillingRepository(client, integrationDB), nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, nil, NewHTTPUpstream(cfg), &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			body := `{"model":"gpt-5.1","stream":true,"input":"hello"}`
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
			c.Writer = &lifecycleDisconnectedWriter{ResponseWriter: c.Writer, disconnect: cancel}
			result, err := gateway.Forward(ctx, c, account, []byte(body))
			require.EqualValues(t, 1, calls.Load())
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			expected := 300
			if phase == "terminal" {
				require.NoError(t, err)
				expected = 900
			} else {
				require.Error(t, err)
			}
			billable := phase == "partial" || phase == "terminal"
			if !billable {
				require.Nil(t, result)
			} else {
				require.NotNil(t, result)
				require.Equal(t, expected, result.Usage.OutputTokens)
				for i := 0; i < 2; i++ {
					require.NoError(t, gateway.RecordUsage(ctx, &service.OpenAIRecordUsageInput{Result: result, User: user, APIKey: key, Account: account}))
				}
			}
			var balance, charged float64
			var dedup, logs, out int
			require.NoError(t, integrationDB.QueryRowContext(t.Context(), "select balance from users where id=$1", user.ID).Scan(&balance))
			require.NoError(t, integrationDB.QueryRowContext(t.Context(), "select count(*) from usage_billing_dedup where api_key_id=$1 and request_id=$2", key.ID, "client:"+id).Scan(&dedup))
			require.NoError(t, integrationDB.QueryRowContext(t.Context(), "select count(*),coalesce(sum(actual_cost),0),coalesce(sum(output_tokens),0) from usage_logs where api_key_id=$1", key.ID).Scan(&logs, &charged, &out))
			if !billable {
				require.Zero(t, dedup)
				require.Zero(t, logs)
				require.Equal(t, float64(100), balance)
				return
			}
			require.Equal(t, 1, dedup)
			require.Equal(t, 1, logs)
			require.Equal(t, expected, out)
			// 测试使用本地 gpt-5.1 回退报价和 1 倍费率，重复提交不改变金额。
			require.InDelta(t, 4200*2.5e-6+float64(expected)*15e-6, charged, 0.000001)
			require.InDelta(t, 100-charged, balance, 0.000001)
		})
	}
}
