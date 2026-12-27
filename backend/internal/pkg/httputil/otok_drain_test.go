//go:build unit

package httputil

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOtokDrainConcurrentClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for i := 0; i < 100; i++ {
			client, disconnect := context.WithCancel(context.Background())
			transport, cancel := context.WithCancel(context.Background())
			var acquired, released, expired atomic.Int32
			state := &OtokDrainAttempt{
				Budget:  func() time.Duration { acquired.Add(1); return time.Second },
				Expired: func() { expired.Add(1) },
				Release: func() { released.Add(1) },
			}
			ctx, closeBody := state.bind(client, transport, cancel)
			var wg sync.WaitGroup
			wg.Go(closeBody)
			wg.Go(disconnect)
			wg.Go(closeBody)
			wg.Wait()
			synctest.Wait()
			time.Sleep(2 * time.Second)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.EqualValues(t, 1, released.Load())
			require.LessOrEqual(t, acquired.Load(), int32(1))
			require.Zero(t, expired.Load())
		}
	})
}
