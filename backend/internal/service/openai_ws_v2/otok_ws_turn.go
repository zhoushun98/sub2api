package openai_ws_v2

import (
	"context"
	"sync/atomic"
	"time"
)

// 只允许处理已发送的 response.create。连接级累计值永远不能填到中断的轮次。
type otokRelayState struct {
	track, drain bool
	active       atomic.Bool
}

func (s *relayState) otokConfigure(options RelayOptions) {
	s.track = options.OtokTrackTurns
	s.drain = s.track && options.UpstreamDrainTimeout > 0
}

// 除 active 外的计量只在上游 reader 内部或 join 后访问。
func (s *relayState) otokAccept(event string, id *string) bool {
	if !s.track {
		return true
	}
	if !s.active.Load() {
		// session.update 有时也会收到独立完整响应。保留旧有带 ID 终帧回调，拒绝非当前轮进度。
		return isTerminalEvent(event) && *id != "" && *id != s.lastResponseID
	}
	if *id == "" && !isTerminalEvent(event) {
		return true
	}
	active := openAIWSRelayActiveTurnID(s)
	if *id == "" && isTerminalEvent(event) {
		*id = active
	}
	// 前一轮迟到的重复终帧不能消耗新一轮的快照。
	if *id != "" && (*id == s.lastResponseID || (active != "" && *id != active)) {
		if event == "error" || event == "response.failed" {
			s.turnUsage = Usage{}
		}
		return false
	}
	return true
}

func (s *relayState) otokOpaqueFinish() {
	if s.track {
		s.turnUsage = Usage{}
		s.pendingBareError = nil
	}
	s.otokFinish()
}

func (s *relayState) otokFinish() {
	s.active.Store(false)
}

func (s *relayState) otokBegin() {
	s.active.Store(true)
}

func (s *relayState) otokCanDrain(ctx context.Context, sig relayExitSignal) bool {
	if !s.drain {
		return sig.stage == "read_client" && sig.graceful
	}
	return ctx.Err() == nil && s.active.Load() &&
		(sig.stage == "write_client" || (sig.stage == "read_client" && sig.graceful))
}

// 下行写失败可能早于 read_client 退出，此时仍由同一个 reader 读到本轮终帧。
func (s *relayState) otokWriteFailed(drop *atomic.Bool, exitCh chan<- relayExitSignal, err error, wrote bool) bool {
	if s == nil || !s.drain || !s.active.Load() || drop == nil {
		return false
	}
	if !drop.Swap(true) {
		exitCh <- relayExitSignal{stage: "write_client", err: err, wroteDownstream: wrote}
	}
	return true
}

func (s *relayState) otokWaitDrain(ctx context.Context, exitCh <-chan relayExitSignal, budget time.Duration) (relayExitSignal, bool) {
	if !s.drain {
		return waitRelayExit(exitCh, budget)
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	for s.active.Load() {
		select {
		case <-ctx.Done():
			return relayExitSignal{}, false
		case <-timer.C:
			return relayExitSignal{}, false
		case sig := <-exitCh:
			if sig.stage != "read_client" && sig.stage != "write_client" {
				return sig, true
			}
		}
	}
	return relayExitSignal{}, false
}

func (s *relayState) otokInterrupted(now time.Time) *RelayTurnResult {
	if !s.track || !s.active.Load() {
		return nil
	}
	turn := &RelayTurnResult{
		RequestModel: s.currentRequestModel(), RequestID: openAIWSRelayActiveTurnID(s),
		Usage: s.turnUsage,
	}
	if timing := s.activeTurn; timing != nil {
		turn.StartedAt = timing.startAt
		turn.FirstTokenMs = openAIWSRelayCloneIntPtr(timing.firstTokenMs)
		turn.ResponseModel = relayTurnResponseModel(timing)
		turn.ResponseModelConflict = timing.responseModelConflict
		turn.ResponseServiceTier = timing.terminalResponseServiceTier
	} else if pending := s.pendingTurnStart.Load(); pending != nil {
		turn.StartedAt = *pending
	}
	if !turn.StartedAt.IsZero() && now.After(turn.StartedAt) {
		turn.Duration = now.Sub(turn.StartedAt)
	}
	return turn
}
