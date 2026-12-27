package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// 最后一行可能完整，SSE 事件却没有空行结束。仅取同类有效 JSON 的计量，
// 不转发残帧、不把缺少 message_stop 的连接改判为成功。
func (s *GatewayService) otokClaudeTrailingUsage(ctx context.Context, lines []string, usage *ClaudeUsage) {
	if len(lines) == 0 || usage == nil {
		return
	}
	name, data := "", ""
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "event:") {
			if name != "" {
				return
			}
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			if data != "" {
				return
			}
			data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
	var frame struct {
		Type string `json:"type"`
	}
	if json.Unmarshal([]byte(data), &frame) != nil || (name != "" && name != frame.Type) || (frame.Type != "message_delta" && frame.Type != "message_start") {
		return
	}
	next := *usage
	s.parseSSEUsage(data, &next)
	if next != *usage && otokShouldSettlePartial(ctx, next.InputTokens, next.OutputTokens) {
		*usage = next
	}
}

func otokAntigravityPartial(ctx context.Context, r *antigravityStreamResult, err error) bool {
	if r == nil || r.usage == nil || err == nil {
		return false
	}
	var retry *UpstreamFailoverError
	if errors.As(err, &retry) {
		return false
	}
	if !strings.HasPrefix(err.Error(), "stream read error:") && err.Error() != "stream data interval timeout" && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	u := r.usage
	return (u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0) && otokShouldSettlePartial(ctx, u.InputTokens, u.OutputTokens)
}
