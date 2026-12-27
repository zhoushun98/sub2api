package handler

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// 仅应用于收到有效响应后的同步缓存操作。调度、重试仍保留客户端取消信号。
func otokVideoBillingContext(ctx context.Context, endpoint service.GrokMediaEndpoint) (context.Context, context.CancelFunc) {
	if (isGrokVideoCreateEndpoint(endpoint) || endpoint.IsVideoLookupRequest() && endpoint != service.SeedanceEndpointDelete) && service.OtokDrainEnabled(ctx) {
		return context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	}
	return ctx, func() {}
}

// 创建超时或网关故障可能发生在上游受理之后，禁止在另一个账号重复提交。
func otokVideoAmbiguousCreate(ctx context.Context, endpoint service.GrokMediaEndpoint, status int, user, key int64) bool {
	if isGrokVideoCreateEndpoint(endpoint) && (status == 0 || status == 408 || status >= 500) && service.OtokDrainEnabled(ctx) {
		otokVideoAudit("", user, key, "create_outcome_unknown")
		return true
	}
	return false
}

func otokVideoAudit(id string, user, key int64, reason string) {
	logger.L().Warn("otok.video.needs_reconciliation", zap.String("task_id", id), zap.Int64("user_id", user), zap.Int64("api_key_id", key), zap.String("reason", reason))
}

func otokVideoClaimError(err error, id string, user, key int64) {
	if err != nil {
		otokVideoAudit(id, user, key, "claim_failed")
	}
}

func (h *OpenAIGatewayHandler) otokVideoContentFailure(c *gin.Context, log *zap.Logger, key *service.APIKey, subject middleware.AuthSubject, subscription *service.UserSubscription, account *service.Account, endpoint service.GrokMediaEndpoint, id string, result *service.OpenAIForwardResult) {
	if endpoint != service.GrokMediaEndpointVideoContent || result == nil || result.VideoCount != 1 || id == "" || result.ResponseID != id || !service.OtokPartialUsageEnabled(c.Request.Context()) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 4*time.Second)
	defer cancel()
	// 进入转发前已校验任务归属。新增下载失败结算还要求创建时的价格快照完好。
	pending, err := h.gatewayService.LoadGrokVideoPendingBilling(ctx, id, subject.UserID, key.ID)
	if err != nil || pending == nil {
		otokVideoAudit(id, subject.UserID, key.ID, "content_pending_missing")
		return
	}
	if bill := prepareGrokVideoCompletionBilling(ctx, h, log, key, subject, id, result); bill != nil {
		recordGrokMediaUsage(c, h, log, key, subject, subscription, account, bill, bill.Model, nil, id)
	}
}

var otokVideoWorkers = make(chan struct{}, 4)

func otokVideoCreatedAt(raw string) time.Time {
	created, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil || created.After(time.Now()) {
		return time.Time{}
	}
	return created
}

// 用户查状态、下载和后台核对都取创建时刻的分时倍率，避免先领取的查询决定价格。
func otokVideoPricingAt(pending *service.GrokVideoPendingBilling) time.Time {
	if pending == nil || !pending.OtokUseCreatedAt {
		return time.Time{}
	}
	return otokVideoCreatedAt(pending.CreatedAt)
}

func otokVideoReconcileEnabled(ctx context.Context) bool {
	return os.Getenv("OTOK_VIDEO_RECONCILE_ENABLED") == "1" && service.OtokPartialUsageEnabled(ctx)
}

// 只保存标量。检查时重新加载归属和计费主体，不留存 Gin、HTTP 请求、提示词、密钥或签名 URL。
type otokVideoTask struct {
	id, created, platform, origin string
	user, key, group, account     int64
}

func (h *OpenAIGatewayHandler) otokWatchVideo(ctx context.Context, key *service.APIKey, account *service.Account, sub *service.UserSubscription, id, created string) {
	// 日志可比对去重表，覆盖进程在延迟查询前重启的情况。现有缓存没有可枚举的待处理索引。
	logger.L().Info("otok.video.pending", zap.String("task_id", id), zap.Int64("user_id", key.UserID), zap.Int64("api_key_id", key.ID), zap.Int64("account_id", account.ID), zap.String("created_at", created))
	if !otokVideoReconcileEnabled(ctx) {
		return
	}
	if h.apiKeyService == nil || key.GroupID == nil || key.Group == nil || key.Group.Platform != account.Platform || key.Group.IsSubscriptionType() || sub != nil || otokVideoCreatedAt(created).IsZero() || len(id) > 256 {
		otokVideoAudit(id, key.UserID, key.ID, "unsupported_context")
		return
	}
	task := otokVideoTask{id: id, created: created, platform: account.Platform, origin: service.HashUsageRequestPayload([]byte(account.GetCredential("base_url"))), user: key.UserID, key: key.ID, group: *key.GroupID, account: account.ID}
	select {
	case otokVideoWorkers <- struct{}{}:
		go h.otokRunVideoTask(task)
	default:
		otokVideoAudit(id, key.UserID, key.ID, "queue_full")
	}
}

func (h *OpenAIGatewayHandler) otokRunVideoTask(task otokVideoTask) {
	defer func() {
		<-otokVideoWorkers
		if recover() != nil {
			otokVideoAudit(task.id, task.user, task.key, "worker_panic")
		}
	}()
	for _, delay := range []time.Duration{30 * time.Second, time.Minute, 90 * time.Second} {
		time.Sleep(delay)
		if os.Getenv("OTOK_VIDEO_RECONCILE_ENABLED") != "1" {
			break
		}
		if h.otokCheckVideo(task) {
			return
		}
	}
	otokVideoAudit(task.id, task.user, task.key, "unconfirmed")
}

func (t otokVideoTask) matches(key *service.APIKey) bool {
	return key != nil && key.ID == t.key && key.UserID == t.user && key.User != nil && key.User.ID == t.user &&
		key.IsActive() && key.User.IsActive() && key.GroupID != nil && *key.GroupID == t.group &&
		key.Group != nil && key.Group.ID == t.group && key.Group.Platform == t.platform && key.Group.IsActive() && !key.Group.IsSubscriptionType()
}

func (h *OpenAIGatewayHandler) otokCheckVideo(t otokVideoTask) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	key, err := h.apiKeyService.GetByID(ctx, t.key)
	if err != nil || !t.matches(key) {
		return false
	}
	s := h.gatewayService
	owner, err := s.ResolveGrokMediaVideoRequestAccount(ctx, key.GroupID, t.id, t.user, t.key)
	if err != nil || owner != t.account {
		return false
	}
	pending, err := s.LoadGrokVideoPendingBilling(ctx, t.id, t.user, t.key)
	if err != nil || pending == nil || !pending.OtokUseCreatedAt || pending.CreatedAt != t.created || strings.TrimSpace(pending.Model) == "" {
		return false
	}
	hash := service.GrokMediaVideoRequestSessionHash(t.id, t.user, t.key)
	sel, _, err := s.SelectMediaVideoRequestAccount(ctx, key.GroupID, hash, t.account, "", t.platform)
	if sel != nil && sel.ReleaseFunc != nil {
		defer sel.ReleaseFunc()
	}
	if err != nil || sel == nil || !sel.Acquired || sel.Account == nil || sel.Account.ID != t.account || sel.Account.Platform != t.platform || service.HashUsageRequestPayload([]byte(sel.Account.GetCredential("base_url"))) != t.origin {
		return false
	}
	done, terminal := s.OtokVideoPollCompletion(ctx, sel.Account, t.id)
	if done == nil {
		return terminal
	}
	subject := middleware.AuthSubject{UserID: t.user}
	var bill *service.OpenAIForwardResult
	endpoint := EndpointVideos
	if t.platform == service.PlatformOpenAI {
		endpoint = EndpointSeedanceTasks
		bill = prepareSeedanceCompletionBilling(ctx, h, key, subject, t.id, done)
	} else {
		bill = prepareGrokVideoCompletionBilling(ctx, h, logger.L(), key, subject, t.id, done)
	}
	if bill == nil {
		return true
	} // 领取失败已有告警，其他观察者已领取则无需重复查询。
	writeCtx, finish := context.WithTimeout(context.Background(), 10*time.Second)
	defer finish()
	err = s.RecordUsage(writeCtx, &service.OpenAIRecordUsageInput{
		PricingAt: bill.OtokVideoPricingAt,
		Result:    bill, APIKey: key, User: key.User, Account: sel.Account, InboundEndpoint: endpoint, UpstreamEndpoint: endpoint,
		APIKeyService: h.apiKeyService, QuotaPlatform: t.platform, RequestPayloadHash: service.HashUsageRequestPayload([]byte(t.id)),
		ChannelUsageFields: service.ChannelUsageFields{OriginalModel: pending.OriginalModel, ChannelMappedModel: bill.Model},
	})
	if err != nil {
		release, cancelRelease := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelRelease()
		otokVideoClaimError(s.ReleaseGrokVideoBilling(release, t.id, t.user, t.key), t.id, t.user, t.key)
		otokVideoAudit(t.id, t.user, t.key, "billing_failed")
		return false
	}
	return true
}
