package handler

import (
	"context"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// 仅由三个 Gemini 专用入口在最终读取失败时调用，换号与成功路径在各自分支处理。
// Chat 和 Responses 兼容入口已有 #5148 部分用量逻辑，不重复提交。
func (h *GatewayHandler) otokSubmitGeminiPartial(c *gin.Context, result *service.ForwardResult, apiKey *service.APIKey, account *service.Account, subscription *service.UserSubscription, pricingAt time.Time, mapping service.ChannelMappingResult, reqModel string, body []byte, fs *FailoverState, parsed *service.ParsedRequest) {
	if result == nil || !service.OtokPartialUsageEnabled(c.Request.Context()) || service.GetOpsCyberPolicy(c) != nil {
		return
	}
	u := result.Usage
	if result.ImageCount <= 0 && u.InputTokens <= 0 && u.OutputTokens <= 0 && u.CacheReadInputTokens <= 0 && u.CacheCreationInputTokens <= 0 {
		return
	}
	if parsed != nil {
		effort := service.NormalizeClaudeOutputEffort(parsed.OutputEffort)
		stampForwardRequestedReasoningEffort(result, effort)
		if result.ReasoningEffort == nil {
			result.ReasoningEffort = effort
		}
		if result.ReasoningEffort == nil && parsed.ThinkingEnabled {
			result.ReasoningEffort = service.DefaultEffortForThinkingEnabled(firstNonEmptyString(result.UpstreamModel, result.Model))
		}
	}
	input := &service.RecordUsageInput{
		Result: result, QuotaPlatform: service.QuotaPlatform(c.Request.Context(), apiKey),
		APIKey: apiKey, User: apiKey.User, Account: account,
		Subscription: subscription, PricingAt: pricingAt, APIKeyService: h.apiKeyService,
		InboundEndpoint: GetInboundEndpoint(c), UpstreamEndpoint: GetUpstreamEndpoint(c, account.Platform),
		UserAgent: c.GetHeader("User-Agent"), IPAddress: ip.GetClientIP(c), SessionID: service.ExtractClientSessionID(c),
		RequestPayloadHash: service.HashUsageRequestPayload(body), ForceCacheBilling: fs.ForceCacheBillingFor(account.ID),
		ChannelUsageFields: clientRequestedUsageFields(c, mapping, reqModel, result.UpstreamModel),
	}
	h.submitMandatoryUsageRecordTask(c.Request.Context(), func(ctx context.Context) {
		if err := h.gatewayService.RecordUsage(ctx, input); err != nil {
			logger.L().Error("otok.gemini.partial_usage_failed", zap.Int64("account_id", account.ID), zap.Int64("api_key_id", apiKey.ID), zap.Error(err))
		}
	})
}
