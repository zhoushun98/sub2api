package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// 只有已准入的模型请求使用独立上游时限。取令牌、退避和重试仍看原始客户端信号。
// 写失败可能早于 net/http 取消请求，显式通知读侧启动同一段限时续读。
// 此对象只供转发 goroutine 使用，不能跨账号复用，也不交给异步入账任务。
type otokGeminiForward struct {
	gin.ResponseWriter
	c               *gin.Context
	client          context.Context
	cancel          context.CancelFunc
	inference       bool
	disconnected    bool
	writeFailed     bool
	failed          bool
	finalizing      bool
	deliveredImages int
	readErr         error
}

func otokBeginGeminiForward(ctx context.Context, c *gin.Context, inference bool) *otokGeminiForward {
	f := &otokGeminiForward{c: c, client: ctx, inference: inference}
	if inference && OtokDrainEnabled(ctx) {
		f.client, f.cancel = context.WithCancel(ctx)
		f.ResponseWriter, c.Writer = c.Writer, f
	}
	return f
}

// Chat 和 Responses 旧路径没有图片观察器。灰度外不能让图片计数改变原来的中断判定。
func (f *otokGeminiForward) beginCompatImages() {
	if f.cancel != nil {
		beginGeminiImageOutputObservation(f.c)
	}
}

func otokObserveGeminiCompatImages(c *gin.Context, data []byte) {
	if _, enabled := c.Writer.(*otokGeminiForward); enabled {
		observeGeminiImageOutputs(c, data)
	}
}

func (f *otokGeminiForward) close() {
	if f.cancel != nil {
		f.c.Writer = f.ResponseWriter
		f.cancel()
	}
}

func (f *otokGeminiForward) send(upstream HTTPUpstream, req *http.Request, proxy string, account *Account) (*http.Response, error) {
	if f.cancel != nil && f.gone() {
		return nil, f.client.Err()
	}
	if err := f.client.Err(); err != nil {
		return nil, err
	}
	if f.cancel != nil {
		// 换成续读 context 时要带上调用方设置的传输 profile，否则会丢掉长流的 HTTP/2 PING 保活。
		profile := HTTPUpstreamProfileFromContext(req.Context())
		req = req.WithContext(WithHTTPUpstreamProfile(OtokBillableUpstreamContext(f.client), profile))
	}
	return upstream.Do(req, proxy, account.ID, account.Concurrency)
}

func (f *otokGeminiForward) gone() bool {
	if !f.disconnected && !f.finalizing && (f.client.Err() != nil || f.c.Request != nil && f.c.Request.Context().Err() != nil) {
		f.disconnected = true
		f.cancel()
	}
	return f.disconnected
}

func (f *otokGeminiForward) writeResult(size, n int, err error) (int, error) {
	if err != nil || n != size {
		f.disconnected = true
		f.writeFailed = true
		f.cancel()
	} else {
		f.deliveredImages = observedGeminiImageOutputs(f.c)
	}
	// 下游不可再写。让已有解析循环读完计量，不让兼容层因写错直接退出。
	return size, nil
}

func (f *otokGeminiForward) Write(data []byte) (int, error) {
	if f.gone() {
		return len(data), nil
	}
	n, err := f.ResponseWriter.Write(data)
	return f.writeResult(len(data), n, err)
}

func (f *otokGeminiForward) WriteString(s string) (int, error) {
	if f.gone() {
		return len(s), nil
	}
	n, err := f.ResponseWriter.WriteString(s)
	return f.writeResult(len(s), n, err)
}

func (f *otokGeminiForward) Flush() {
	if !f.gone() {
		f.ResponseWriter.Flush()
	}
}

func otokGeminiWriterGone(c *gin.Context) bool {
	w, ok := c.Writer.(*otokGeminiForward)
	return ok && w.gone()
}

func otokGeminiOutputParts(c *gin.Context, response map[string]any) []map[string]any {
	if otokGeminiWriterGone(c) {
		return nil
	}
	return extractGeminiParts(response)
}

// Responses 的最后一帧内容已写成功，恰在上游 EOF 取消时仍按原顺序保存会话再发终态。
// 之前写失败或已进入续读的流不能在这里恢复写入。
func otokGeminiFinalizeResponses(c *gin.Context, completed bool) {
	if w, ok := c.Writer.(*otokGeminiForward); ok && completed && !w.disconnected {
		w.finalizing = true
	}
}

func otokGeminiVertexPartial(usage *ClaudeUsage, finished bool, stream *antigravityStreamResult) *geminiStreamResult {
	result := &geminiStreamResult{usage: usage, finished: finished}
	if stream != nil {
		result.firstTokenMs = stream.firstTokenMs
	}
	return result
}

func (f *otokGeminiForward) interactionResult(result *ForwardResult, id string, failed bool) (*ForwardResult, string, error) {
	f.failed = failed
	result, err := f.result(result, true)
	if err != nil {
		return result, "", err
	}
	return result, id, nil
}

// 结束前收到的图片不一定已送达。只允许原生透传路径按实际写成功的图片数计费。
// 兼容桥不能因续读到了 finishReason 就按模型名称补一张图。
func (f *otokGeminiForward) result(result *ForwardResult, native bool) (*ForwardResult, error) {
	if !f.disconnected && f.readErr == nil {
		return result, nil
	}
	usage := &result.Usage
	if !native {
		result.ImageCount = 0
	} else if f.disconnected {
		result.ImageCount = f.deliveredImages
	} else {
		result.ImageCount = observedGeminiImageOutputs(f.c)
	}
	result.ImageEndpoint = result.ImageCount > 0
	if result.ImageCount == 0 {
		if usage.ImageOutputTokens > 0 {
			usage.OutputTokens = max(0, usage.OutputTokens-usage.ImageOutputTokens)
			usage.ImageOutputTokens = 0
		} else if (f.writeFailed || !result.ClientDisconnect) && observedGeminiImageOutputs(f.c) > f.deliveredImages {
			// 上游未拆分各模态且图片未交付，无法证明输出中哪些是文本。
			usage.OutputTokens = 0
		}
	}
	result.ClientDisconnect = result.ClientDisconnect || f.disconnected
	// 不把断开后读到的失败或空回包作为一次成功请求提交给按次计价。
	if f.failed || (result.ImageCount == 0 && !usage.hasObservedTokens()) {
		if f.readErr != nil {
			return nil, f.readErr
		}
		return nil, context.Canceled
	}
	return result, f.readErr
}

// 仅由读取失败调用。重试、带内失败、无真实计量一律走原有错误路径。
func otokGeminiPartialAllowed(c *gin.Context, usage *ClaudeUsage, err error, failed bool) bool {
	if failed || err == nil || errors.Is(err, io.EOF) || c == nil || c.Request == nil || !usage.hasObservedTokens() ||
		usage.InputTokens < 0 || usage.OutputTokens < 0 || usage.CacheReadInputTokens < 0 || usage.ImageOutputTokens < 0 {
		return false
	}
	var failover *UpstreamFailoverError
	return !errors.As(err, &failover) && otokShouldSettlePartial(c.Request.Context(), usage.InputTokens, usage.OutputTokens)
}

func otokGeminiFailure(data []byte) bool {
	_, failed := detectGeminiResponseSignal(data)
	return failed
}

func otokGeminiObserveFailure(c *gin.Context, failed bool) bool {
	if f, ok := c.Writer.(*otokGeminiForward); ok && failed {
		f.failed = true
	}
	return failed
}

// 保留原有响应体大小限制和错误响应。仅当网络报错前已收到完整 JSON，才允许
// 从同一份有界缓冲区提取计量。调用者仍然拿到原错误，不把读失败当作成功。
type otokGeminiJSONReader struct {
	io.Reader
	err error
}

func (r *otokGeminiJSONReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
		return n, io.EOF
	}
	return n, err
}

func otokReadGeminiJSON(body io.Reader, cfg *config.Config, c *gin.Context) ([]byte, error) {
	r := &otokGeminiJSONReader{Reader: body}
	data, err := ReadUpstreamResponseBody(r, cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}
	return data, r.err
}

func otokGeminiJSONUsage(data []byte, interactions bool) *ClaudeUsage {
	if !gjson.ValidBytes(data) || otokGeminiFailure(data) {
		return nil
	}
	if interactions {
		if _, failed := detectGeminiInteractionFailureSignal(data); failed || !strings.EqualFold(gjson.GetBytes(data, "status").String(), "completed") || countGeminiInteractionImageOutputs(data) > 0 {
			return nil
		}
		return extractGeminiInteractionUsage(data)
	}
	data, _ = unwrapGeminiResponse(data)
	if countGeminiImageOutputs(data) > 0 {
		return nil
	}
	return extractGeminiUsage(data)
}

// 非流式 JSON 或 OAuth 聚合 SSE 读取失败时仅结算可信的文本计量，
// 不触发会话写入或按模型名称推算图片张数。
func (f *otokGeminiForward) bufferedPartial(usage *ClaudeUsage, err error, resp *http.Response, requestID, model, mapped, location string, account *Account, start time.Time, effort *string) *ForwardResult {
	if !f.inference || usage == nil || usage.ImageOutputTokens > 0 || isImageGenerationModel(model) || isImageGenerationModel(mapped) || !otokGeminiPartialAllowed(f.c, usage, err, false) {
		return nil
	}
	return &ForwardResult{
		RequestID: requestID, UpstreamHeaders: resp.Header, Usage: *usage, Model: model, UpstreamModel: mapped,
		UpstreamResponseModel: observedUpstreamResponseModel(f.c), UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(f.c),
		Duration: time.Since(start), ClientDisconnect: f.client.Err() != nil, ReasoningEffort: effort,
		UpstreamPriceMultiplier: VertexUpstreamPriceMultiplier(account, mapped, location),
	}
}
