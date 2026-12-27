package service

import (
	"context"
	"errors"
	"io"
	"net/http"

	openaiwsv2 "github.com/Wei-Shaw/sub2api/internal/service/openai_ws_v2"
)

// relay 已 join 上游 reader，此时只取未完成轮次，连接级聚合结果不参与计费。
func otokWSInterrupted(ctx context.Context, turn *openaiwsv2.RelayTurnResult, number int, meta *openAIWSPassthroughUsageMeta, headers http.Header, hooks *OpenAIWSIngressHooks, err error) bool {
	var ingress *openAIWSIngressTurnError
	if turn == nil || hooks == nil || hooks.AfterTurn == nil {
		// 终帧先于下行写回完成结算。写失败时不能再凭空产生下一轮回调。
		return turn == nil && number > 1 && errors.As(err, &ingress) && ingress.stage == "write_client" && OtokDrainEnabled(ctx)
	}
	transport := err == nil || (errors.As(err, &ingress) && (ingress.stage == "read_upstream" || ingress.stage == "write_client" || ingress.stage == "client_disconnected"))
	if err == nil {
		// 客户端正常关闭仍然是当前响应缺终帧。原连接的退出语义由调用方保留。
		err = io.ErrUnexpectedEOF
	}
	if hooks.TurnStarted != nil && !turn.StartedAt.IsZero() {
		hooks.TurnStarted(number, turn.StartedAt)
	}
	var result *OpenAIForwardResult
	var failover *UpstreamFailoverError
	if transport && ctx.Err() == nil && !errors.As(err, &failover) && (turn.Usage.InputTokens > 0 || turn.Usage.OutputTokens > 0) && OtokPartialUsageEnabled(ctx) {
		err = &OtokWSTransportError{Cause: err}
		model, upstream := meta.turnModels(turn.RequestModel)
		result = &OpenAIForwardResult{
			RequestID: turn.RequestID,
			Usage: OpenAIUsage{
				InputTokens: turn.Usage.InputTokens, OutputTokens: turn.Usage.OutputTokens,
				ImageInputTokens: turn.Usage.ImageInputTokens, ImageOutputTokens: turn.Usage.ImageOutputTokens,
				CacheCreationInputTokens: turn.Usage.CacheCreationInputTokens,
				CacheReadInputTokens:     turn.Usage.CacheReadInputTokens,
			},
			Model: model, UpstreamModel: openAIWSDifferentModel(model, upstream),
			UpstreamResponseModel: turn.ResponseModel, UpstreamResponseModelConflict: turn.ResponseModelConflict,
			UpstreamResponseServiceTier: normalizeObservedOpenAIServiceTier(turn.ResponseServiceTier),
			ServiceTier:                 meta.serviceTier.Load(), ReasoningEffort: meta.reasoningEffort.Load(),
			RequestedReasoningEffort: meta.requestedReasoningEffort.Load(),
			Stream:                   true, OpenAIWSMode: true,
			FirstTokenMs: turn.FirstTokenMs, Duration: turn.Duration, ResponseHeaders: cloneHeader(headers),
		}
	}
	hooks.AfterTurn(number, result, err)
	return true
}
