package service

import (
	"context"
	"errors"
	"hash/fnv"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

type otokBillingKey struct{}
type otokNewDrainKey struct{}
type otokRouteKey struct{}

type otokUpstreamReceipt struct {
	status      int
	requestHash string
}

func otokPluginAttempt(ctx context.Context) (context.Context, context.CancelFunc) {
	if !OtokDrainEnabled(ctx) {
		return context.WithCancel(ctx)
	}
	return httputil.NewUpstreamAttemptContext(ctx, httputil.DefaultUpstreamDrainTimeout)
}

func otokAntigravityContext(ctx context.Context, action string) context.Context {
	if action == "streamGenerateContent" || action == "generateContent" {
		return OtokBillableUpstreamContext(ctx)
	}
	return ctx
}

type otokBillingPolicy struct {
	partial, drain, audit bool
	accounts, endpoints   string
	extension             time.Duration
}

func otokFlag(key string) bool {
	v, ok := os.LookupEnv(key)
	if !ok {
		return true
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(v))
	return err == nil && enabled
}

func otokReadPolicy(id string) otokBillingPolicy {
	p := otokBillingPolicy{
		partial:   otokFlag("OTOK_PARTIAL_USAGE_ENABLED"),
		drain:     otokFlag("OTOK_DRAIN_ENABLED"),
		audit:     otokFlag("OTOK_BILLING_AUDIT_ENABLED"),
		accounts:  strings.TrimSpace(os.Getenv("OTOK_BILLING_ACCOUNT_IDS")),
		endpoints: strings.TrimSpace(os.Getenv("OTOK_BILLING_ENDPOINTS")),
	}
	if s := os.Getenv("OTOK_BILLING_ROLLOUT_PERCENT"); s != "" {
		n, err := strconv.Atoi(s)
		h := fnv.New32a()
		_, _ = h.Write([]byte(id))
		if err != nil || n > 100 || n <= int(h.Sum32()%100) || (id == "" && n < 100) {
			p.partial = false
			p.drain = false
		}
	}
	// 额外等待必须显式开启，独立于响应头、读空闲及已有的非流式和生图超时。
	if n, err := strconv.Atoi(os.Getenv("OTOK_DRAIN_EXTENDED_SECONDS")); err == nil && n > 0 && n <= 1800 {
		p.extension = time.Duration(n) * time.Second
	}
	return p
}

// 只保留异步计量所需标量，不捕获 Gin、请求正文或原始请求 context。
type otokBillingTrace struct {
	policy       otokBillingPolicy
	id, endpoint string
	start        time.Time
	slotTTL      time.Duration
	slot         context.Context
	releaseSlot  context.CancelFunc
	route        atomic.Pointer[string]
	upstream     atomic.Pointer[otokUpstreamReceipt]
	account      atomic.Int64
	user         atomic.Int64
	attempts     atomic.Int64
	left         atomic.Int64
	submitted    atomic.Bool
	reported     atomic.Bool
	expired      atomic.Bool
	limited      atomic.Bool
	partial      atomic.Bool
	budget       atomic.Int64
}

func otokTrace(ctx context.Context) *otokBillingTrace {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(otokBillingKey{}).(*otokBillingTrace)
	return t
}

func (p otokBillingPolicy) accepts(account int64) bool {
	if p.accounts == "" {
		return true
	}
	if account <= 0 {
		return false
	}
	for _, v := range strings.Split(p.accounts, ",") {
		if strings.TrimSpace(v) == strconv.FormatInt(account, 10) {
			return true
		}
	}
	return false
}

func (p otokBillingPolicy) includes(endpoint string) bool {
	if p.endpoints == "" {
		return true
	}
	for _, v := range strings.Split(p.endpoints, ",") {
		if strings.TrimSpace(v) == endpoint {
			return true
		}
	}
	return false
}

func OtokPartialUsageEnabled(ctx context.Context) bool {
	if t := otokTrace(ctx); t != nil {
		return t.policy.partial && t.policy.accepts(t.account.Load())
	}
	return otokStandaloneFlag("OTOK_PARTIAL_USAGE_ENABLED")
}

func OtokDrainEnabled(ctx context.Context) bool {
	if t := otokTrace(ctx); t != nil {
		return t.policy.drain && t.policy.accepts(t.account.Load())
	}
	return otokStandaloneFlag("OTOK_DRAIN_ENABLED")
}

// 内部直接调用没有入口和账号信息，不能绕过分桶或白名单。
func otokStandaloneFlag(key string) bool {
	percent := os.Getenv("OTOK_BILLING_ROLLOUT_PERCENT")
	return (percent == "" || percent == "100") && os.Getenv("OTOK_BILLING_ACCOUNT_IDS") == "" &&
		os.Getenv("OTOK_BILLING_ENDPOINTS") == "" && os.Getenv(key) != "" && otokFlag(key)
}

func otokShouldSettlePartial(ctx context.Context, input, output int) bool {
	if input < 0 || output < 0 {
		return false
	}
	enabled := OtokPartialUsageEnabled(ctx)
	if t := otokTrace(ctx); t != nil {
		t.partial.Store(true)
		if t.policy.audit {
			t.log().Warn("otok.billing.partial", zap.Int("input_tokens", input), zap.Int("output_tokens", output), zap.Bool("enabled", enabled))
		}
	}
	return enabled
}

// OtokBillableUpstreamContext 仅在真正发送推理请求时使用。调度、鉴权、重试仍使用原 ctx。
func OtokBillableUpstreamContext(ctx context.Context) context.Context {
	if ctx == nil || ctx.Err() != nil || !OtokDrainEnabled(ctx) {
		return ctx
	}
	return httputil.DetachUpstreamContext(context.WithValue(ctx, otokNewDrainKey{}, true), httputil.DefaultUpstreamDrainTimeout)
}

func otokClaudeBridgeContext(ctx context.Context, clientStream, upstreamStream bool) (context.Context, context.CancelFunc) {
	if OtokDrainEnabled(ctx) {
		return detachStreamUpstreamContext(ctx, clientStream)
	}
	return detachStreamUpstreamContext(ctx, upstreamStream)
}

func OtokWatchBilling(ctx context.Context, endpoint string, slotMinutes ...int) (context.Context, func()) {
	id, _ := ctx.Value(ctxkey.ClientRequestID).(string)
	if id == "" {
		id, _ = ctx.Value(ctxkey.RequestID).(string)
	}
	slot, release := context.WithCancel(context.Background())
	ttl := 30 * time.Minute
	if len(slotMinutes) > 0 && slotMinutes[0] > 0 {
		ttl = time.Duration(slotMinutes[0]) * time.Minute
	}
	t := &otokBillingTrace{policy: otokReadPolicy(id), id: id, endpoint: endpoint, start: time.Now(), slot: slot, releaseSlot: release, slotTTL: ttl}
	// 网关默认只观察。必须显式设置放量比例后，才能扩大断连续读和异常计费。
	if os.Getenv("OTOK_BILLING_ROLLOUT_PERCENT") == "" || !t.policy.includes(endpoint) {
		t.policy.partial, t.policy.drain = false, false
	}
	base := context.WithValue(ctx, otokBillingKey{}, t)
	stop := func() bool { return false }
	if t.policy.audit || t.policy.drain {
		stop = context.AfterFunc(ctx, t.disconnect)
	}
	if t.policy.drain {
		base = httputil.WithOtokAttemptFactory(base, t.attempt)
	}
	return base, func() {
		stop()
		release()
		if t.policy.audit && !t.submitted.Load() && !t.reported.Load() && (t.partial.Load() || (ctx.Err() != nil && t.attempts.Load() > 0)) {
			t.log().Warn("otok.billing.no_submission")
		}
	}
}

func (t *otokBillingTrace) disconnect() {
	t.left.CompareAndSwap(0, time.Now().UnixNano())
	// 用户槽经常早于选号取得。断开时再按最终选中账号判断，灰度外照旧立即归还。
	if !t.policy.accepts(t.account.Load()) {
		t.releaseSlot()
	}
}

// 出站只记录有限枚举，不能把用户路径、查询参数、Authorization 或响应头原文带进日志。
func OtokUpstreamRoute(req *http.Request) context.Context {
	ctx := req.Context()
	t := otokTrace(ctx)
	if t == nil || req.URL == nil {
		return ctx
	}
	route := "other"
	path := strings.TrimRight(req.URL.Path, "/")
	for _, suffix := range []string{"/responses", "/chat/completions", "/messages", "/alpha/search", "/embeddings", ":streamGenerateContent", ":generateContent", "/interactions"} {
		if strings.HasSuffix(path, suffix) {
			route = suffix
			break
		}
	}
	t.attempts.Add(1)
	t.route.Store(&route)
	t.upstream.Store(nil)
	return context.WithValue(ctx, otokRouteKey{}, route)
}

func OtokObserveResponse(ctx context.Context, resp *http.Response) {
	t := otokTrace(ctx)
	if t == nil || !t.policy.audit || resp == nil {
		return
	}
	r := &otokUpstreamReceipt{status: resp.StatusCode}
	for _, key := range []string{"X-Request-Id", "Xai-Request-Id", "Request-Id", "X-Client-Request-Id"} {
		if id := strings.TrimSpace(resp.Header.Get(key)); id != "" && len(id) <= 256 {
			r.requestHash = HashUsageRequestPayload([]byte(id))
			break
		}
	}
	t.upstream.Store(r)
}

func OtokSelectAccount(ctx context.Context, userID, accountID int64) {
	if t := otokTrace(ctx); t != nil {
		t.user.Store(userID)
		t.account.Store(accountID)
	}
}

// OtokSlotContext 只用于已取得的名额，排队和退避仍要响应客户端取消。
func OtokSlotContext(ctx context.Context) context.Context {
	if t := otokTrace(ctx); t != nil && t.policy.drain {
		return t.slot
	}
	return ctx
}

func (t *otokBillingTrace) log() *zap.Logger {
	fields := []zap.Field{zap.String("client_request_id", t.id), zap.String("endpoint", t.endpoint), zap.Int64("account_id", t.account.Load()),
		zap.Int64("user_id", t.user.Load()), zap.Int64("attempts", t.attempts.Load()), zap.Bool("drain_expired", t.expired.Load()),
		zap.Bool("drain_limited", t.limited.Load()), zap.Int64("budget_ms", t.budget.Load())}
	if left := t.left.Load(); left > 0 {
		fields = append(fields, zap.Int64("since_disconnect_ms", time.Since(time.Unix(0, left)).Milliseconds()))
	}
	if route := t.route.Load(); route != nil {
		fields = append(fields, zap.String("upstream_route", *route))
	}
	if r := t.upstream.Load(); r != nil {
		fields = append(fields, zap.Int("upstream_status", r.status), zap.String("upstream_id_hash", r.requestHash))
	}
	return logger.L().With(fields...)
}

type otokDrainLimits struct {
	mu              sync.Mutex
	total           int
	accounts, users map[int64]int
}

var otokDrains = otokDrainLimits{accounts: make(map[int64]int), users: make(map[int64]int)}

func (l *otokDrainLimits) acquire(user, account int64) func() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= 8 || l.accounts[account] >= 2 || l.users[user] >= 1 {
		return nil
	}
	l.total++
	l.accounts[account]++
	l.users[user]++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.total--
		if l.accounts[account]--; l.accounts[account] == 0 {
			delete(l.accounts, account)
		}
		delete(l.users, user)
	}
}

func (t *otokBillingTrace) attempt(ctx context.Context, base time.Duration, explicit bool) *httputil.OtokDrainAttempt {
	account, user := t.account.Load(), t.user.Load()
	if !t.policy.accepts(account) {
		return nil
	}
	route, _ := ctx.Value(otokRouteKey{}).(string)
	fresh, _ := ctx.Value(otokNewDrainKey{}).(bool)
	platform, _ := ctx.Value(ctxkey.Platform).(string)
	extend := !explicit && t.policy.extension > base &&
		((t.endpoint == "/v1/responses" && ((platform == PlatformGrok && route == "/responses") || (platform == PlatformZhipu && route == "/chat/completions"))) ||
			(t.endpoint == "/v1/chat/completions" && platform == PlatformOpenAI && route == "/responses"))
	var release func()
	return &httputil.OtokDrainAttempt{
		Budget: func() time.Duration {
			t.disconnect()
			budget := base
			if fresh || extend {
				release = otokDrains.acquire(user, account)
				if release == nil {
					t.limited.Store(true)
					if fresh {
						budget = 0
					}
				} else {
					if extend {
						budget = t.policy.extension
					}
					// 延长部分不跨过默认槽位过期时间，预留收尾时间。
					if remaining := t.slotTTL - time.Minute - time.Since(t.start); budget > remaining {
						budget = remaining
						if !fresh && budget < base {
							budget = base
						}
						if budget < 0 {
							budget = 0
						}
					}
				}
			}
			t.budget.Store(budget.Milliseconds())
			return budget
		},
		Expired: func() { t.expired.Store(true) },
		Release: func() {
			if release != nil {
				release()
			}
		},
	}
}

// OtokUsageTraceContext 只交接账务追踪状态，不把客户端取消信号传入异步 worker。
func OtokUsageTraceContext(parent, base context.Context) context.Context {
	if t := otokTrace(parent); t != nil {
		return context.WithValue(base, otokBillingKey{}, t)
	}
	return base
}

func OtokUsageTaskSubmitted(ctx context.Context) {
	if t := otokTrace(ctx); t != nil {
		t.submitted.Store(true)
	}
}

// 部分计量和断开后取回的最终计量都不能因队列溢出被采样丢弃。
func OtokMustRecord(ctx context.Context) bool {
	t := otokTrace(ctx)
	return t != nil && ((t.partial.Load() && OtokPartialUsageEnabled(ctx)) ||
		((ctx.Err() != nil || t.left.Load() != 0) && OtokDrainEnabled(ctx)))
}

func OtokUsageTaskDropped(ctx context.Context) {
	if t := otokTrace(ctx); t != nil && t.policy.audit {
		t.log().Warn("otok.billing.queue_dropped")
	}
}

func otokUsageWriteFailed(ctx context.Context, row *UsageLog) {
	if t := otokTrace(ctx); t != nil && t.policy.audit {
		t.log().Warn("otok.billing.usage_write_failed", zap.Int64("api_key_id", row.APIKeyID), zap.Float64("calculated_cost", row.ActualCost))
	}
}

func otokPricingFailed(ctx context.Context) {
	if t := otokTrace(ctx); t != nil && t.policy.audit {
		t.log().Warn("otok.billing.pricing_failed")
	}
}

func otokBillingReceipt(ctx context.Context, row *UsageLog, result *UsageBillingApplyResult, err error) {
	t := otokTrace(ctx)
	if t == nil || row == nil || !t.policy.audit {
		return
	}
	t.reported.Store(true)
	state := "applied"
	switch {
	case errors.Is(err, ErrUsageBillingRequestConflict):
		state = "conflict"
	case err != nil:
		state = "failed"
	case result == nil:
		state = "no_receipt"
	case !result.Applied:
		state = "deduplicated"
	case row.ActualCost == 0:
		state = "zero"
	}
	if state == "applied" && t.left.Load() == 0 && !t.partial.Load() {
		return
	}
	t.log().Warn("otok.billing.receipt", zap.String("outcome", state), zap.Int64("api_key_id", row.APIKeyID),
		zap.Int64("billing_account_id", row.AccountID), zap.Int("tokens", row.TotalTokens()), zap.Bool("partial", t.partial.Load()),
		zap.Float64("calculated_cost", row.ActualCost))
}
