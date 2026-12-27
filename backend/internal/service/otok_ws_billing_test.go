//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type otokWSTurnCapture struct {
	number int
	result *OpenAIForwardResult
	err    error
}

func otokWSTurnHooks(ch chan<- otokWSTurnCapture) func(*gin.Context) *OpenAIWSIngressHooks {
	return func(*gin.Context) *OpenAIWSIngressHooks {
		return &OpenAIWSIngressHooks{AfterTurn: func(turn int, result *OpenAIForwardResult, err error) {
			ch <- otokWSTurnCapture{turn, result, err}
		}}
	}
}

func otokWSTakeTurn(t *testing.T, ch <-chan otokWSTurnCapture) otokWSTurnCapture {
	t.Helper()
	select {
	case turn := <-ch:
		return turn
	case <-time.After(3 * time.Second):
		t.Fatal("等待轮次回调超时")
	}
	return otokWSTurnCapture{}
}

func TestOtokWSNativeEarlyEOFReturnsUsage(t *testing.T) {
	for _, enabled := range []string{"1", "0"} {
		t.Run(enabled, func(t *testing.T) {
			t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", enabled)
			cfg := passthroughLifecycleConfig()
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
			cfg.Gateway.OpenAIWS.QueueLimitPerConn = 4
			cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = false
			account := passthroughLifecycleAccount()
			account.Extra = map[string]any{"responses_websockets_v2_enabled": true}
			upstream := &openAIWSCaptureConn{events: [][]byte{
				[]byte(`{"type":"response.created","response":{"id":"resp_cut","model":"gpt-5.1"}}`),
				[]byte(`{"type":"response.in_progress","response":{"id":"resp_cut","usage":{"input_tokens":8,"output_tokens":5}}}`),
			}}
			svc := newPassthroughLifecycleService(cfg, newStagedPassthroughConn())
			pool := newOpenAIWSConnPool(cfg)
			pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: upstream})
			svc.openaiWSPool = pool
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ch := make(chan otokWSTurnCapture, 4)
			server, done := startPassthroughLifecycleServerWithHooks(t, ctx, svc, account, otokWSTurnHooks(ch))
			defer server.Close()
			client := dialPassthroughLifecycleClient(t, server)
			defer func() { _ = client.CloseNow() }()
			turn := otokWSTakeTurn(t, ch)
			require.Error(t, turn.err)
			require.Equal(t, 1, turn.number)
			if enabled == "1" {
				var transport *OtokWSTransportError
				require.ErrorAs(t, turn.err, &transport)
				require.NotNil(t, turn.result)
				require.Equal(t, OpenAIUsage{InputTokens: 8, OutputTokens: 5}, turn.result.Usage)
				require.Equal(t, "resp_cut", turn.result.RequestID)
				require.True(t, turn.result.OpenAIWSMode)
			} else {
				require.Nil(t, turn.result)
			}
			select {
			case err := <-done:
				require.Error(t, err)
			case <-ctx.Done():
				t.Fatal("轮次退出超时")
			}
			require.Empty(t, ch)
			upstream.mu.Lock()
			closed, writes := upstream.closed, len(upstream.writes)
			upstream.mu.Unlock()
			require.True(t, closed)
			require.Equal(t, 1, writes)
		})
	}
}

func TestOtokWSPassthroughPartialIsPerTurn(t *testing.T) {
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	ch := make(chan otokWSTurnCapture, 4)
	upstream := newStagedPassthroughConn()
	svc := newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream)
	server, done := startPassthroughLifecycleServerWithHooks(t, ctx, svc, passthroughLifecycleAccount(), otokWSTurnHooks(ch))
	defer server.Close()
	client := dialPassthroughLifecycleClient(t, server)
	defer func() { _ = client.CloseNow() }()
	requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
	upstream.Send(`{"type":"response.completed","response":{"id":"resp_first","usage":{"input_tokens":42,"output_tokens":7}}}`)
	_, err := readPassthroughLifecycleFrame(t, client, 2*time.Second)
	require.NoError(t, err)
	first := otokWSTakeTurn(t, ch)
	require.NoError(t, first.err)
	require.Equal(t, 1, first.number)
	require.Equal(t, "resp_first", first.result.RequestID)
	require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.1"}`)))
	requirePassthroughUpstreamWrite(t, upstream, 2*time.Second)
	upstream.Send(`{"type":"response.in_progress","response":{"id":"resp_second","usage":{"input_tokens":4,"output_tokens":5}}}`)
	_, err = readPassthroughLifecycleFrame(t, client, 2*time.Second)
	require.NoError(t, err)
	upstream.Fail(io.ErrUnexpectedEOF)
	_, err = readPassthroughLifecycleFrame(t, client, 2*time.Second)
	require.Error(t, err)
	second := otokWSTakeTurn(t, ch)
	var transport *OtokWSTransportError
	require.ErrorAs(t, second.err, &transport)
	require.Equal(t, 2, second.number)
	require.NotNil(t, second.result)
	require.Equal(t, "resp_second", second.result.RequestID)
	require.Equal(t, OpenAIUsage{InputTokens: 4, OutputTokens: 5}, second.result.Usage)
	select {
	case err := <-done:
		require.Error(t, err)
	case <-ctx.Done():
		t.Fatal("轮次退出超时")
	}
	require.Empty(t, ch)
}

func TestOtokWSBridgeTransportOnly(t *testing.T) {
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	const explicit = `data: {"type":"error","error":{"code":"invalid_request","message":"invalid request"}}` + "\n\n"
	const progress = `data: {"type":"response.in_progress","response":{"id":"resp_cut","usage":{"input_tokens":4,"output_tokens":7}}}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"bye"}` + "\n\n"
	for _, tc := range []struct {
		name, platform, tail string
		readErr              error
		transport            bool
	}{
		{"early_eof", PlatformOpenAI, "", nil, true},
		{"unexpected_eof", PlatformOpenAI, "", io.ErrUnexpectedEOF, true},
		{"explicit_failure", PlatformGrok, explicit, nil, false},
		{"bare_error", PlatformOpenAI, explicit, nil, false},
		{"done_without_terminal", PlatformOpenAI, "data: [DONE]\n\n", nil, false},
		{"bare_error_then_read_error", PlatformOpenAI, explicit, io.ErrUnexpectedEOF, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader = strings.NewReader(progress + tc.tail)
			if tc.readErr != nil {
				body = io.MultiReader(body, iotest.ErrReader(tc.readErr))
			}
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body)}}
			svc := &OpenAIGatewayService{cfg: passthroughLifecycleConfig(), httpUpstream: upstream}
			account := &Account{ID: 13, Platform: tc.platform, Type: AccountTypeAPIKey, Concurrency: 1}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			payload := []byte(`{"type":"response.create","model":"grok-4.7","input":"hi"}`)
			result, err := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, account, "sk-test", payload, len(payload), "grok-4.7", "", "", "", "", 1, nil, func([]byte) error { return nil })
			require.Error(t, err)
			require.NotNil(t, result, "%v", err)
			require.Equal(t, OpenAIUsage{InputTokens: 4, OutputTokens: 7}, result.Usage)
			var transport *OtokWSTransportError
			if tc.transport {
				require.ErrorAs(t, err, &transport)
			} else {
				require.NotErrorAs(t, err, &transport)
			}
		})
	}
}

func TestOtokWSBridgeWriteDeadlinePreservesUsage(t *testing.T) {
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	body := "data: " + `{"type":"keepalive"}` + "\n\n" + "data: " + `{"type":"response.completed","response":{"id":"resp_end","usage":{"input_tokens":4,"output_tokens":7}}}` + "\n\n"
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}}
	svc := &OpenAIGatewayService{cfg: passthroughLifecycleConfig(), httpUpstream: upstream}
	account := &Account{ID: 13, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	payload := []byte(`{"type":"response.create","model":"gpt-5","input":"hi"}`)
	writes := 0
	result, err := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, account, "sk-test", payload, len(payload), "gpt-5", "", "", "", "", 1, nil, func([]byte) error { writes++; return context.DeadlineExceeded })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotNil(t, result)
	require.Equal(t, "resp_end", result.RequestID)
	require.Equal(t, OpenAIUsage{InputTokens: 4, OutputTokens: 7}, result.Usage)
	require.Equal(t, 1, writes)
}

func TestOtokWSConflictingIdentityAndCompletedWrite(t *testing.T) {
	t.Setenv("OTOK_PARTIAL_USAGE_ENABLED", "1")
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	ctx := context.Background()
	d := (&OpenAIGatewayService{}).otokWSDrain(ctx)
	defer d.stop()
	_, id := d.event([]byte(`{"type":"response.created","id":"evt_1","response":{"id":"resp_1"}}`))
	require.Equal(t, "resp_1", id)
	_, id = d.event([]byte(`{"type":"response.in_progress","id":"evt_2","response_id":"resp_2","usage":{"input_tokens":9}}`))
	require.Equal(t, "resp_2", id)
	var transport *OtokWSTransportError
	require.NotErrorAs(t, d.readError(io.ErrUnexpectedEOF, true, false), &transport)
	writeErr := wrapOpenAIWSIngressTurnError("write_client", io.EOF, true)
	require.True(t, otokWSInterrupted(ctx, nil, 2, nil, nil, nil, writeErr))
}

func TestOtokWSDrainKeepsControlCancellationAndHardDeadline(t *testing.T) {
	t.Setenv("OTOK_DRAIN_ENABLED", "1")
	svc := &OpenAIGatewayService{cfg: passthroughLifecycleConfig()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d := svc.otokWSDrain(ctx)
	defer d.stop()
	require.Equal(t, time.Second, d.budget)
	d.budget = 20 * time.Millisecond
	require.True(t, d.start(io.EOF))
	select {
	case <-d.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("未达到续读截止时间")
	}
	require.NoError(t, ctx.Err())
	next := svc.otokWSDrain(ctx)
	defer next.stop()
	require.True(t, next.start(io.EOF))
	cancel()
	require.ErrorIs(t, next.ctx.Err(), context.Canceled)
	t.Setenv("OTOK_DRAIN_ENABLED", "0")
	require.Zero(t, svc.otokWSDrainBudget(context.Background()))
}
