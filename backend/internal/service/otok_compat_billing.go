package service

import (
	"bufio"
	"errors"
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// 仍由上游 DTO 决定终帧的字段、覆盖顺序和计价，只按 total_tokens 佐证的差额补独立推理。
func otokCompatTerminalUsage(c *gin.Context, usage *OpenAIUsage, dto *apicompat.ResponsesUsage) {
	final := copyOpenAIUsageFromResponsesUsage(dto)
	if dto != nil && dto.OutputTokensDetails != nil && openAIUsageHasTokens(&final) && otokCompatEnabled(c) {
		final.OutputTokens = int(xai.IncludeIndependentReasoningTokens(
			int64(dto.InputTokens), int64(dto.OutputTokens), int64(dto.TotalTokens), int64(dto.OutputTokensDetails.ReasoningTokens),
		))
	}
	otokMergeResponsesFinalUsage(c, usage, final)
}

func otokCompatEnabled(c *gin.Context) bool {
	return c != nil && c.Request != nil && OtokPartialUsageEnabled(c.Request.Context())
}

// 供应商可在每个 delta 上带进度用量。只有独立用量帧才可代替 [DONE]。
// finish_reason 仍然是有效终态。
func otokCompatObserveRawChunk(c *gin.Context, state *openAIRawStreamTerminalState, payload string) {
	state.ObserveDataLine(payload)
	if state.sawUsage && gjson.Get(payload, "choices.0").Exists() && otokCompatEnabled(c) {
		state.sawUsage = false
	}
}

// 仅给中途退出分支提供用量。完整终帧仍由原有协议逻辑处理。
type otokCompatEvidence struct {
	identity otokResponsesIdentity
	failed   bool
}

func (e *otokCompatEvidence) observe(c *gin.Context, payload string) {
	if e.failed || e.identity.conflict || !otokInspectResponses(c) {
		return
	}
	data := []byte(payload)
	e.identity.observe(c.Request.Context(), data)
	e.failed = otokResponsesFailureFrame(data, gjson.GetBytes(data, "type").String())
}

func (e *otokCompatEvidence) partial(usage OpenAIUsage) OpenAIUsage {
	if e.failed || e.identity.conflict {
		return OpenAIUsage{}
	}
	return usage
}

// 已收到 [DONE] 且缺少 Responses 终帧属于协议异常，不能按传输中断结算。
func otokCompatDoneUsage(c *gin.Context, usage OpenAIUsage) OpenAIUsage {
	if otokInspectResponses(c) {
		return OpenAIUsage{}
	}
	return usage
}

// 仅为不会再重放的读取中断提交用量。错误交回原 handler 决定如何回写客户端。
// 真正的 failover 和单独处理的风控必须留空，避免对一次请求结算两次。
func otokCompatBufferedPartial(
	c *gin.Context, resp *http.Response, usage OpenAIUsage, prior openAICompatPriorModelAudit,
	model, billingModel, upstreamModel string, start time.Time, err error,
) (*OpenAIForwardResult, error) {
	var failover *UpstreamFailoverError
	if errors.As(err, &failover) || errors.Is(err, bufio.ErrTooLong) || errors.Is(err, errSSETransportLimit) ||
		!otokCompatCanSettle(c, &usage) {
		return nil, err
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	prior.apply(observer)
	return &OpenAIForwardResult{
		RequestID:                     firstNonEmpty(resp.Header.Get("x-request-id"), resp.Header.Get("xai-request-id")),
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         model,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observer.Model(),
		UpstreamResponseModelConflict: observer.Conflict(),
		UpstreamResponseServiceTier:   observer.ServiceTier(),
		UpstreamEndpoint:              openAIResponsesUpstreamEndpoint,
		ClientDisconnect:              c.Request.Context().Err() != nil,
		Duration:                      time.Since(start),
	}, err
}

func otokCompatCanSettle(c *gin.Context, usage *OpenAIUsage) bool {
	if c == nil || c.Request == nil || !openAIUsageHasTokens(usage) ||
		usage.InputTokens < 0 || usage.OutputTokens < 0 || GetOpsCyberPolicy(c) != nil || GetOpsOpenAISafety(c) != nil {
		return false
	}
	return otokShouldSettlePartial(c.Request.Context(), usage.InputTokens, usage.OutputTokens)
}

// 只补齐计价维度，不能沿正常成功路径更新会话绑定或调度状态。
func otokCompatPartialPricing(c *gin.Context, result *OpenAIForwardResult, err error, body []byte, reasoning *apicompat.ResponsesReasoning) {
	if result == nil || err == nil || !otokCompatEnabled(c) {
		return
	}
	var failover *UpstreamFailoverError
	if errors.As(err, &failover) {
		return
	}
	result.ServiceTier = resolvedOpenAIUpstreamServiceTier(c, extractOpenAIServiceTierFromBody(body))
	if reasoning != nil && reasoning.Effort != "" {
		effort := reasoning.Effort
		result.ReasoningEffort = &effort
	}
}

// 原生 Anthropic 的 input_tokens 不含缓存，先复用正常路径的转换再交给 OpenAI 计费。
func otokCompatAnthropicPartial(
	c *gin.Context, resp *http.Response, usage *ClaudeUsage, model, billingModel, upstreamModel string,
	reasoningEffort *string, start time.Time, err error,
) (*OpenAIForwardResult, error) {
	tokens := claudeUsageToOpenAIUsage(usage)
	if !otokCompatCanSettle(c, &tokens) {
		return nil, err
	}
	return &OpenAIForwardResult{
		RequestID:        resp.Header.Get("x-request-id"),
		UpstreamHeaders:  resp.Header,
		Usage:            tokens,
		Model:            model,
		BillingModel:     billingModel,
		UpstreamModel:    upstreamModel,
		UpstreamEndpoint: "/v1/messages",
		ReasoningEffort:  reasoningEffort,
		ClientDisconnect: c.Request.Context().Err() != nil,
		Duration:         time.Since(start),
	}, err
}
