package httputil

import (
	"context"
	"sync"
	"time"
)

// OtokDrainAttempt 只接管显式解绑的计费请求。预算按断开时刻计算，释放跟随响应体。
type OtokDrainAttempt struct {
	Budget  func() time.Duration
	Expired func()
	Release func()
}
type otokAttemptKey struct{}
type OtokAttemptFactory func(ctx context.Context, timeout time.Duration, explicit bool) *OtokDrainAttempt

func WithOtokAttemptFactory(ctx context.Context, factory OtokAttemptFactory) context.Context {
	return context.WithValue(ctx, otokAttemptKey{}, factory)
}

func otokAttempt(ctx context.Context, timeout time.Duration, explicit bool) *OtokDrainAttempt {
	if build, _ := ctx.Value(otokAttemptKey{}).(OtokAttemptFactory); build != nil {
		return build(ctx, timeout, explicit)
	}
	return nil
}

// 关闭和取消可并发。调用方收到 release 返回时，不允许再启动定时器或占用续读名额。
func (a *OtokDrainAttempt) bind(client context.Context, ctx context.Context, cancel context.CancelFunc) (context.Context, context.CancelFunc) {
	if client.Err() != nil {
		// 断开后不再发起新尝试，避免重试重新取得整段等待时间。
		cancel()
		a.Release()
		return ctx, cancel
	}
	var mu sync.Mutex
	var timer *time.Timer
	closed := false
	expire := func() {
		mu.Lock()
		defer mu.Unlock()
		if !closed {
			a.Expired()
			cancel()
		}
	}
	stop := context.AfterFunc(client, func() {
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return
		}
		if d := a.Budget(); d > 0 {
			timer = time.AfterFunc(d, expire)
		} else {
			a.Expired()
			cancel()
		}
	})
	return ctx, func() {
		stop()
		mu.Lock()
		defer mu.Unlock()
		if closed {
			return
		}
		closed = true
		if timer != nil {
			timer.Stop()
		}
		cancel()
		a.Release()
	}
}
