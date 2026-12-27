package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/tidwall/gjson"
)

// OtokWSTransportError 只在原始读写边界标记中断。裸 error 后的 EOF 即使能解包出读错也不打标。
type OtokWSTransportError struct{ Cause error }

func (e *OtokWSTransportError) Error() string { return e.Cause.Error() }
func (e *OtokWSTransportError) Unwrap() error { return e.Cause }

// WS 的 ctx 还承载租约和抢占信号，不能整体解绑。只有下行写失败才启动本轮的绝对时限。
type otokWSDrain struct {
	ctx        context.Context
	cancel     context.CancelFunc
	budget     time.Duration
	timer      *time.Timer
	writeErr   error
	identify   bool
	rejected   bool
	responseID string
	control    context.Context
}

func (s *OpenAIGatewayService) otokWSDrainBudget(ctx context.Context) time.Duration {
	if !OtokDrainEnabled(ctx) {
		return 0
	}
	if read := s.openAIWSReadTimeout(); read > 0 && read < httputil.DefaultUpstreamDrainTimeout {
		return read
	}
	return httputil.DefaultUpstreamDrainTimeout
}

func (s *OpenAIGatewayService) otokWSDrain(ctx context.Context) *otokWSDrain {
	readCtx, cancel := context.WithCancel(ctx)
	return &otokWSDrain{control: ctx, ctx: readCtx, cancel: cancel, budget: s.otokWSDrainBudget(ctx), identify: OtokPartialUsageEnabled(ctx)}
}

func (d *otokWSDrain) start(err error) bool {
	disconnected := isOpenAIWSClientDisconnectError(err)
	if d.budget <= 0 {
		return disconnected
	}
	var transport net.Error
	if !disconnected && !errors.As(err, &transport) && !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if d.timer == nil {
		if !disconnected {
			d.writeErr = fmt.Errorf("write client websocket event: %w", err)
		}
		d.timer = time.AfterFunc(d.budget, d.cancel)
	}
	return true
}

func (d *otokWSDrain) stop() {
	if d.timer != nil {
		d.timer.Stop()
	}
	d.cancel()
}

func (d *otokWSDrain) cause(err error) error {
	if d.writeErr != nil {
		return errors.Join(d.writeErr, err)
	}
	return err
}

func (d *otokWSDrain) transport(err error) error {
	if err == nil || d.rejected || !d.identify || d.control.Err() != nil || errors.Is(err, bufio.ErrTooLong) || errors.Is(err, errSSETransportLimit) {
		return err
	}
	return &OtokWSTransportError{Cause: err}
}

func (d *otokWSDrain) endError(err error, sawDone bool) error {
	if sawDone {
		return d.cause(err)
	}
	return d.transport(d.cause(err))
}

func (d *otokWSDrain) readError(err error, written, disconnected bool) error {
	cause := d.cause(fmt.Errorf("read upstream websocket event: %w", err))
	return wrapOpenAIWSIngressTurnError("read_upstream", d.transport(cause), !otokWSCanRetry(written, disconnected))
}

func (d *otokWSDrain) writeError() error {
	return wrapOpenAIWSIngressTurnError("write_client", d.transport(d.writeErr), true)
}

func otokWSWriteResult(closed *bool, err error) error {
	if err != nil {
		*closed = true
	}
	return err
}

func otokWSCanRetry(written, disconnected bool) bool {
	return !written && !disconnected
}

// 顶层 id 常指向 event。只在终帧缺少 response 身份时使用该字段。
func (d *otokWSDrain) event(frame []byte) (string, string) {
	event, id, response := parseOpenAIWSEventEnvelope(frame)
	if event == "error" || event == "response.failed" {
		d.rejected = true
	}
	if !d.identify {
		return event, id
	}
	if response.Get("id").String() == "" {
		if responseID := strings.TrimSpace(gjson.GetBytes(frame, "response_id").String()); responseID != "" {
			id = responseID
		} else if !isOpenAIWSTerminalEvent(event) {
			id = ""
		}
	}
	if id != "" {
		if d.responseID != "" && d.responseID != id {
			// 两个响应混在同一轮时无法可靠归属，禁止错误补记。
			d.rejected = true
		}
		d.responseID = id
	}
	return event, id
}

// 只交回最终尝试的真实快照。外层会先处理恢复和重试，结束当前轮时才回调。
func otokWSReadResult(ctx context.Context, usage OpenAIUsage, responseID, model, upstream string, payload []byte, requested *string, observed *upstreamResponseModelObserver, headers http.Header, started time.Time, first *int) *OpenAIForwardResult {
	if usage.InputTokens < 0 || usage.OutputTokens < 0 || (usage.InputTokens == 0 && usage.OutputTokens == 0) || !OtokPartialUsageEnabled(ctx) {
		return nil
	}
	return &OpenAIForwardResult{
		RequestID: responseID, Usage: usage, Model: model, UpstreamModel: upstream,
		UpstreamResponseModel: observed.Model(), UpstreamResponseModelConflict: observed.Conflict(),
		UpstreamResponseServiceTier: observed.ServiceTier(),
		ServiceTier:                 resolvedOpenAIUpstreamServiceTierFromObserver(observed, extractOpenAIServiceTierFromBody(payload)),
		ReasoningEffort:             ApplyThinkingEnabledFallback(extractOpenAIReasoningEffortFromBody(payload, upstream, model), payload, upstream),
		RequestedReasoningEffort:    requested,
		Stream:                      openAIWSPayloadBoolFromRaw(payload, "stream", true), OpenAIWSMode: true,
		ResponseHeaders: cloneHeader(headers), Duration: time.Since(started), FirstTokenMs: first,
	}
}
