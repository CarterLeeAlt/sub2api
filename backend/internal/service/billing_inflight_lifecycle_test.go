//go:build unit

package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type failedReleaseInflightCache struct{ *memInflightCache }

func (c *failedReleaseInflightCache) ReleaseInflightBalance(context.Context, int64, string) error {
	return errors.New("Redis release unavailable")
}

func TestInflightReservation_ReleaseFailureStopsRenewalAndExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &failedReleaseInflightCache{newMemInflightCache(1)}
		svc := newInflightSvc(t, cache, 1)
		res, err := svc.ReserveInflight(context.Background(), &User{ID: 4}, nil, nil, 0.9)
		require.NoError(t, err)
		done := res.Acquire()
		res.HandlerDone()
		time.Sleep(3 * time.Second)
		require.Equal(t, 1, cache.count())
		done()
		renews := cache.renews.Load()
		time.Sleep(2 * time.Second)
		require.Equal(t, renews, cache.renews.Load())
		require.Zero(t, cache.count(), "failed Redis cleanup must fall back to TTL without keeping a goroutine alive")
	})
}

func TestInflightReservation_MixedReferencesRenewUntilLastRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newMemInflightCache(1)
		svc := newInflightSvc(t, cache, 1)
		res, err := svc.ReserveInflight(context.Background(), &User{ID: 1}, nil, nil, 0.9)
		require.NoError(t, err)
		defer res.Release()
		ordinary, durable := res.Acquire(), res.AcquireDurable()
		res.HandlerDone()
		durable()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.Equal(t, 1, cache.count(), "finishing durable work cannot end an ordinary task's hold")
		require.Positive(t, cache.renews.Load())
		ordinary()
		ordinary()
		durable()
		res.HandlerDone()
		require.Zero(t, cache.count())
		require.Equal(t, int32(1), cache.releaseCt.Load())
		require.Zero(t, res.refs.Load())
		renews := cache.renews.Load()
		time.Sleep(3 * time.Second)
		require.Equal(t, renews, cache.renews.Load())
	})
}

func TestInflightReservation_ConcurrentReferenceCompletion(t *testing.T) {
	for _, ending := range []string{"complete", "release", "detach"} {
		t.Run(ending, func(t *testing.T) {
			cache := newMemInflightCache(1)
			svc := newInflightSvc(t, cache, 60)
			res, err := svc.ReserveInflight(t.Context(), &User{ID: 2}, nil, nil, 0.9)
			require.NoError(t, err)
			var acquired, completed sync.WaitGroup
			start := make(chan struct{})
			for i := range 64 {
				acquired.Add(1)
				completed.Go(func() {
					var done func()
					if i%2 == 0 {
						done = res.Acquire()
					} else {
						done = res.AcquireDurable()
					}
					acquired.Done()
					<-start
					done()
					done()
					res.HandlerDone()
				})
			}
			acquired.Wait()
			switch ending {
			case "release":
				res.Release()
			case "detach":
				res.DetachForRecovery()
			}
			close(start)
			completed.Wait()
			res.Acquire()()
			res.AcquireDurable()()
			require.Zero(t, res.refs.Load(), "late done calls must not underflow the reference count")
			select {
			case <-res.renewDone:
			default:
				t.Fatal("all terminal paths must stop renewal")
			}
			if ending == "detach" {
				require.Equal(t, 1, cache.count())
				require.Zero(t, cache.releaseCt.Load())
				require.NoError(t, svc.ReleaseRecoveredInflight(t.Context(), res.Snapshot()))
			}
			require.Zero(t, cache.count())
			require.Equal(t, int32(1), cache.releaseCt.Load())
		})
	}
}

func TestInflightReservation_DetachLeavesOnlyTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := newMemInflightCache(1)
		svc := newInflightSvc(t, cache, 1)
		res, err := svc.ReserveInflight(context.Background(), &User{ID: 3}, nil, nil, 0.9)
		require.NoError(t, err)
		done := res.AcquireDurable()
		res.HandlerDone()
		time.Sleep(3 * time.Second)
		require.Equal(t, 1, cache.count())
		res.DetachForRecovery()
		done()
		res.Release()
		require.Zero(t, cache.releaseCt.Load())
		time.Sleep(2 * time.Second)
		require.Zero(t, cache.count(), "process handoff cannot renew indefinitely")
	})
}
