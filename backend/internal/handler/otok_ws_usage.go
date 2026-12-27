package handler

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// 一个连接内的 AfterTurn 串行执行。跨换号只推进已结算轮次，重试不会消耗新编号。
type otokWSTurnIDs struct {
	prefix  string
	settled int
	last    int
}

func (b *otokWSTurnIDs) beginAttempt() { b.last = 0 }

func (b *otokWSTurnIDs) snapshot(ctx context.Context, turn int, result *service.OpenAIForwardResult) *service.OpenAIForwardResult {
	if b.last != turn {
		b.last = turn
		b.settled++
	}
	if strings.TrimSpace(result.RequestID) != "" || (!service.OtokPartialUsageEnabled(ctx) && !service.OtokDrainEnabled(ctx)) {
		return result
	}
	if b.prefix == "" {
		b.prefix = "ws:" + rand.Text() + ":"
	}
	// 只给账务副本补 ID。原始结果仍由网关用于 previous_response_id 和连接粘性。
	snapshot := *result
	snapshot.RequestID = b.prefix + strconv.Itoa(b.settled)
	return &snapshot
}

func otokWSBillableError(ctx context.Context, result *service.OpenAIForwardResult, err error, cyberMarked bool) bool {
	var failover *service.UpstreamFailoverError
	if result == nil || cyberMarked || errors.As(err, &failover) {
		return false
	}
	if result.ImageCount > 0 {
		return true
	}
	var transport *service.OtokWSTransportError
	if !errors.As(err, &transport) {
		return false
	}
	u := result.Usage
	return u.InputTokens >= 0 && u.OutputTokens >= 0 && (u.InputTokens > 0 || u.OutputTokens > 0) && service.OtokPartialUsageEnabled(ctx)
}

func otokWSScheduleOK(result *service.OpenAIForwardResult, err error) bool {
	return err == nil && openAIForwardSucceededForScheduling(result)
}

func (h *OpenAIGatewayHandler) otokSubmitWSUsage(ctx context.Context, result *service.OpenAIForwardResult, err error, task service.UsageRecordTask) {
	if err != nil {
		h.submitMandatoryUsageRecordTask(ctx, task)
		return
	}
	h.submitOpenAIUsageRecordTask(ctx, result, task)
}
