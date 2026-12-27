package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// 只有已知的读取中断点才可以带出计量。不能仅凭上下文已取消或错误文本
// 判断，显式失败、整流、换号、风控和本地转换错误均保留原处理。
type otokResponsesReadError struct {
	error
	clientDisconnected bool
	streamID           string
}

func (e *otokResponsesReadError) Unwrap() error { return e.error }

func otokResponsesInterrupted(err error, clientDisconnected, failed bool) error {
	if failed || errors.Is(err, bufio.ErrTooLong) || errors.Is(err, errSSETransportLimit) || errors.Is(err, errOpenAISSEPanic) {
		return err
	}
	return &otokResponsesReadError{error: err, clientDisconnected: clientDisconnected}
}

// 每次上游尝试只比较 response.id，不用事件自身的 id 或 item.id。
type otokResponsesIdentity struct {
	id       string
	conflict bool
}

func (r *otokResponsesIdentity) observe(ctx context.Context, data []byte) {
	if r.conflict || !bytes.Contains(data, []byte(`"response"`)) {
		return
	}
	id := strings.TrimSpace(gjson.GetBytes(data, "response.id").String())
	if id == "" || id == r.id {
		return
	}
	if r.id == "" {
		r.id = id
		return
	}
	r.conflict = true
	// 不记录上游返回的 ID 或内容。
	if t := otokTrace(ctx); t != nil {
		if t.policy.audit {
			t.log().Warn("otok.billing.response_id_conflict")
		}
	} else {
		logger.FromContext(ctx).Warn("otok.billing.response_id_conflict")
	}
}

func (r *otokResponsesIdentity) interrupted(err error, disconnected, failed bool) error {
	if r.conflict {
		return err
	}
	out := otokResponsesInterrupted(err, disconnected, failed)
	if evidence, ok := out.(*otokResponsesReadError); ok {
		evidence.streamID = r.id
	}
	return out
}

func (r *otokResponsesIdentity) gone(ctx context.Context, c *gin.Context, disconnected bool, usage *OpenAIUsage) bool {
	if r.conflict {
		usage = nil
	}
	return otokResponsesGone(ctx, c, disconnected, usage)
}

// 同一次转发只走一遍正常的结果构造，保留渠道定价、图片、推理和缓存元数据。
// 到此处尚未入账。原错误由 finish 交还 handler，不能写入成功响应的会话绑定。
type otokResponsesPartial struct {
	err                error
	clientDisconnected bool
}

func (p *otokResponsesPartial) retain(ctx context.Context, c *gin.Context, err error, result any) bool {
	interrupted, ok := err.(*otokResponsesReadError)
	if !ok || GetOpsCyberPolicy(c) != nil || GetOpsOpenAISafety(c) != nil {
		return false
	}
	var failover *UpstreamFailoverError
	if errors.As(err, &failover) {
		return false
	}
	var usage *OpenAIUsage
	var images, searches int
	switch r := result.(type) {
	case *openaiStreamingResult:
		if r != nil {
			r.responseID = interrupted.streamID
			usage, images, searches = r.usage, r.imageCount, r.searchCount
		}
	case *openaiStreamingResultPassthrough:
		if r != nil {
			r.responseID = interrupted.streamID
			usage, images = r.usage, r.imageCount
		}
	case *openaiNonStreamingResult:
		if r != nil {
			usage, images, searches = r.usage, r.imageCount, r.searchCount
		}
	case *openaiNonStreamingResultPassthrough:
		if r != nil {
			usage, images = r.usage, r.imageCount
		}
	}
	if usage == nil || usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.ImageOutputTokens < 0 ||
		(!openAIUsageHasTokens(usage) && images == 0 && searches == 0) {
		return false
	}
	if !otokShouldSettlePartial(ctx, usage.InputTokens, usage.OutputTokens) {
		return false
	}
	p.err = interrupted.error
	p.clientDisconnected = interrupted.clientDisconnected || (c != nil && c.Request != nil && c.Request.Context().Err() != nil)
	return true
}

func (p otokResponsesPartial) finish(result *OpenAIForwardResult) (*OpenAIForwardResult, error) {
	if p.err != nil {
		result.ClientDisconnect = p.clientDisconnected
	}
	return result, p.err
}

// ReadUpstreamResponseBody 在读取错误时会丢弃已读字节。让原限长读取器
// 完成一次有界读取，再交还真正的错误，不复制或重新读取整个响应体。
type otokResponsesReader struct {
	io.Reader
	err error
}

func (r *otokResponsesReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if err != nil && err != io.EOF {
		r.err = err
		return n, io.EOF
	}
	return n, err
}

func otokInspectResponses(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	ctx := c.Request.Context()
	t := otokTrace(ctx)
	return OtokPartialUsageEnabled(ctx) || t != nil && t.policy.audit
}

func (s *OpenAIGatewayService) otokReadResponsesBody(r io.Reader, c *gin.Context) ([]byte, error) {
	if r == nil || !otokInspectResponses(c) {
		return ReadUpstreamResponseBody(r, s.cfg, c, openAITooLargeError)
	}
	reader := &otokResponsesReader{Reader: r}
	body, err := ReadUpstreamResponseBody(reader, s.cfg, c, openAITooLargeError)
	if err != nil || reader.err == nil {
		return body, err
	}
	return body, otokResponsesInterrupted(reader.err, false, false)
}

func otokResponsesFailureFrame(body []byte, event string) bool {
	if event == "response.failed" || event == "error" || gjson.GetBytes(body, "status").String() == "failed" || gjson.GetBytes(body, "response.status").String() == "failed" {
		return true
	}
	for _, key := range []string{"error", "response.error"} {
		if field := gjson.GetBytes(body, key); field.Exists() && field.Type != gjson.Null {
			return true
		}
	}
	return false
}

func otokResponsesHeartbeat(event string) bool {
	return event == "ping" || event == "keepalive"
}

// 错误体二次解析使用独立预算。每个 data 行至多代表一个独立帧，另限空行与注释，
// 在转换字符串、按行切片之前就退出。超限不截取前缀推断剩余用量。
const (
	otokPartialMaxBytes  = 2 << 20
	otokPartialMaxLines  = 4096
	otokPartialMaxFrames = 1024
)

func otokPartialSSEWithinBudget(body []byte) bool {
	if bytes.Count(body, []byte("\n")) > otokPartialMaxLines {
		return false
	}
	n := bytes.Count(body, []byte("\ndata:"))
	if bytes.HasPrefix(body, []byte("data:")) {
		n++
	}
	return n > 0 && n <= otokPartialMaxFrames
}

// 非流式也可能收到上游 SSE。只接纳可独立解析的计量，错误帧、心跳和
// 半截 JSON 不能作为依据。原始响应不再写往下游。
func (s *OpenAIGatewayService) otokPartialBuffered(c *gin.Context, body []byte, err error) *openaiNonStreamingResult {
	if _, ok := err.(*otokResponsesReadError); !ok || len(body) == 0 || !otokInspectResponses(c) || len(body) > otokPartialMaxBytes {
		return nil
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	usage := &OpenAIUsage{}
	res := &openaiNonStreamingResult{OpenAIUsage: usage, usage: usage}
	if gjson.ValidBytes(body) {
		event := effectiveOpenAISSEEventType(body, "")
		if otokResponsesFailureFrame(body, event) || otokResponsesHeartbeat(event) {
			return nil
		}
		parsed, ok := extractOpenAIUsageFromJSONBytes(body)
		if !ok {
			return nil
		}
		*usage = parsed
		observer.ObserveOpenAI(body, event)
		res.responseID = extractOpenAIResponseIDFromJSONBytes(body)
		images := newOpenAIImageOutputCounter()
		images.AddJSONResponse(body)
		res.imageCount, res.imageOutputSizes = images.Count(), images.Sizes()
		res.searchCount = countGrokNativeSearchCallsFromJSONBytes(body)
		return res
	}
	// SSE 需要完整的行结束符。保留结尾没有事件分隔空行的完整 JSON 行。
	last := bytes.LastIndexByte(body, '\n')
	if last < 0 || !otokPartialSSEWithinBudget(body[:last+1]) {
		return nil
	}
	var identity otokResponsesIdentity
	images := newOpenAIImageOutputCounter()
	seenSearch := make(map[string]struct{})
	failed := false
	forEachOpenAISSEFrame(string(body[:last+1]), func(event string, data []byte) {
		if failed || otokResponsesHeartbeat(event) || !gjson.ValidBytes(data) {
			return
		}
		identity.observe(c.Request.Context(), data)
		if identity.conflict || otokResponsesFailureFrame(data, event) {
			failed = true
			return
		}
		observer.ObserveOpenAI(data, event)
		if final, ok := extractOpenAIUsageFromJSONBytes(data); ok && openAIStreamEventTypeIsTerminal(effectiveOpenAISSEEventType(data, event)) {
			otokMergeResponsesFinalUsage(c, usage, final)
		} else {
			s.parseSSEUsageBytesWithType(data, event, usage)
		}
		images.AddSSEData(data)
		res.searchCount += countGrokNativeSearchCallsInSSEDataDedup(data, seenSearch)
		res.searchCount = grokSearchCountWithTerminalUsage(res.searchCount, data)
	})
	if failed {
		return nil
	}
	res.responseID = identity.id
	res.imageCount, res.imageOutputSizes = images.Count(), images.Sizes()
	return res
}

func (s *OpenAIGatewayService) otokPartialBufferedPassthrough(c *gin.Context, body []byte, err error) *openaiNonStreamingResultPassthrough {
	r := s.otokPartialBuffered(c, body, err)
	if r == nil {
		return nil
	}
	return &openaiNonStreamingResultPassthrough{OpenAIUsage: r.usage, usage: r.usage, responseID: r.responseID, imageCount: r.imageCount, imageOutputSizes: r.imageOutputSizes}
}

// 首次写入即失败时，框架不会标记输出已开始。客户端已离开时不能据此重放上游。
func otokResponsesGone(ctx context.Context, c *gin.Context, disconnected bool, usage *OpenAIUsage) bool {
	if !disconnected && (c == nil || c.Request == nil || c.Request.Context().Err() == nil) {
		return false
	}
	if OtokPartialUsageEnabled(ctx) {
		return true
	}
	// 灰度外仍走旧分支。仅观察本来会在构造 failover 时丢弃的有效进度。
	if openAIUsageHasTokens(usage) && GetOpsCyberPolicy(c) == nil && GetOpsOpenAISafety(c) == nil {
		otokShouldSettlePartial(ctx, usage.InputTokens, usage.OutputTokens)
	}
	return false
}

// 聚合终帧明确上报零时只审计矛盾值，不新增实扣。原生流式保持旧逻辑。
func otokMergeResponsesFinalUsage(c *gin.Context, usage *OpenAIUsage, final OpenAIUsage) {
	if !openAIUsageHasTokens(&final) && openAIUsageHasTokens(usage) && c != nil && c.Request != nil {
		if t := otokTrace(c.Request.Context()); t != nil && t.policy.audit {
			t.log().Warn("otok.billing.zero_terminal", zap.Int("input_tokens", usage.InputTokens), zap.Int("output_tokens", usage.OutputTokens))
		}
	}
	*usage = final
}
