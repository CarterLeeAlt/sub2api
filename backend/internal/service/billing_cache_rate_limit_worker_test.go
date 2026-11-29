package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type rateLimitWorkerCache struct {
	billingCacheWorkerStub
	mu               sync.Mutex
	data             *APIKeyRateLimitCacheData
	updates          int
	invalidations    int
	updateErr        error
	invalidateErr    error
	applyBeforeError bool
	invalidateCtxErr error
}

func (c *rateLimitWorkerCache) GetAPIKeyRateLimit(context.Context, int64) (*APIKeyRateLimitCacheData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil {
		return nil, errors.New("cache miss")
	}
	copy := *c.data
	return &copy, nil
}

func (c *rateLimitWorkerCache) SetAPIKeyRateLimit(_ context.Context, _ int64, data *APIKeyRateLimitCacheData) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	copy := *data
	c.data = &copy
	return nil
}

func (c *rateLimitWorkerCache) UpdateAPIKeyRateLimitUsage(ctx context.Context, _ int64, cost float64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updates++
	if c.data != nil && (c.updateErr == nil || c.applyBeforeError) {
		c.data.Usage5h += cost
		c.data.Usage1d += cost
		c.data.Usage7d += cost
	}
	return errors.Join(ctx.Err(), c.updateErr)
}

func (c *rateLimitWorkerCache) InvalidateAPIKeyRateLimit(ctx context.Context, _ int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidations++
	c.invalidateCtxErr = ctx.Err()
	if c.invalidateErr == nil {
		c.data = nil
	}
	return c.invalidateErr
}

type rateLimitWorkerLoader struct {
	data  *APIKeyRateLimitData
	calls int
}

func (l *rateLimitWorkerLoader) GetRateLimitData(context.Context, int64) (*APIKeyRateLimitData, error) {
	l.calls++
	return l.data, nil
}

func TestBillingRateLimitWorkerQueueAndFallback(t *testing.T) {
	for _, mode := range []string{"queued", "full", "stopped", "unstarted"} {
		t.Run(mode, func(t *testing.T) {
			cache := &rateLimitWorkerCache{data: &APIKeyRateLimitCacheData{}}
			var svc *BillingCacheService
			want := 0.5
			switch mode {
			case "full":
				svc = &BillingCacheService{cache: cache, cacheWriteChan: make(chan cacheWriteTask, 1)}
				svc.cacheWriteChan <- cacheWriteTask{kind: cacheWriteUpdateRateLimitUsage, apiKeyID: 1, amount: 0.25}
				want += 0.25
			case "unstarted":
				svc = &BillingCacheService{cache: cache}
			default:
				svc = NewBillingCacheService(cache, nil, nil, nil, nil, nil, &config.Config{}, nil)
				if mode == "stopped" {
					svc.Stop()
				}
			}
			t.Cleanup(svc.Stop)
			svc.QueueUpdateAPIKeyRateLimitUsage(1, 0.5)
			if mode == "full" {
				cache.mu.Lock()
				got := cache.data.Usage5h
				cache.mu.Unlock()
				require.Equal(t, 0.5, got, "overflow must finish synchronously before the pending task runs")
				svc.cacheWriteWg.Add(1)
				go svc.cacheWriteWorker(svc.cacheWriteChan)
			}
			svc.Stop()
			data, err := cache.GetAPIKeyRateLimit(t.Context(), 1)
			require.NoError(t, err)
			require.Equal(t, want, data.Usage5h)
			require.Equal(t, want, data.Usage1d)
			require.Equal(t, want, data.Usage7d)
		})
	}
	require.NotPanics(t, func() { (&BillingCacheService{}).QueueUpdateAPIKeyRateLimitUsage(1, 1) })
}

func TestBillingRateLimitWorkerFailureInvalidatesAndReloads(t *testing.T) {
	updateFailure := errors.New("update reply lost")
	for _, asynchronous := range []bool{false, true} {
		for _, applied := range []bool{false, true} {
			cache := &rateLimitWorkerCache{data: &APIKeyRateLimitCacheData{}, updateErr: updateFailure, applyBeforeError: applied}
			svc := NewBillingCacheService(cache, nil, nil, nil, nil, nil, &config.Config{}, nil)
			if !asynchronous {
				svc.Stop()
			}
			svc.QueueUpdateAPIKeyRateLimitUsage(1, 0.25)
			svc.Stop()
			require.Equal(t, 1, cache.updates, "an ambiguous increment must never be replayed")
			require.Equal(t, 1, cache.invalidations)
			require.Nil(t, cache.data)
			now := time.Now()
			loader := &rateLimitWorkerLoader{data: &APIKeyRateLimitData{Usage5h: 0.25, Usage1d: 0.25, Usage7d: 0.25, Window5hStart: &now, Window1dStart: &now, Window7dStart: &now}}
			svc.apiKeyRateLimitLoader = loader
			require.ErrorIs(t, svc.checkAPIKeyRateLimitsWithPending(t.Context(), &APIKey{ID: 1, RateLimit5h: 0.25}, 0), ErrAPIKeyRateLimit5hExceeded)
			require.Equal(t, 1, loader.calls)
			require.Equal(t, 0.25, cache.data.Usage5h, "admission reloads the committed DB amount, without adding the failed delta again")
		}
	}
}

func TestBillingRateLimitWorkerInvalidationUsesFreshContextAndExposesBothErrors(t *testing.T) {
	updateFailure := errors.New("update failed")
	invalidateFailure := errors.New("invalidation failed")
	cache := &rateLimitWorkerCache{updateErr: updateFailure, invalidateErr: invalidateFailure}
	svc := &BillingCacheService{cache: cache}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := svc.updateAPIKeyRateLimitUsageCache(ctx, 12, 0.25)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, updateFailure)
	require.ErrorIs(t, err, invalidateFailure)
	require.NoError(t, cache.invalidateCtxErr)
	require.Equal(t, 1, cache.updates)
	require.Equal(t, 1, cache.invalidations)
}

func TestBillingRateLimitWorkerConcurrentStopAndSubmit(t *testing.T) {
	cache := &rateLimitWorkerCache{data: &APIKeyRateLimitCacheData{}}
	svc := NewBillingCacheService(cache, nil, nil, nil, nil, nil, &config.Config{}, nil)
	const producers = 256
	start := make(chan struct{})
	var workers sync.WaitGroup
	for range producers {
		workers.Go(func() {
			<-start
			svc.QueueUpdateAPIKeyRateLimitUsage(1, 0.25)
		})
	}
	for range 8 {
		workers.Go(func() { <-start; svc.Stop() })
	}
	close(start)
	workers.Wait()
	svc.Stop()
	require.Equal(t, producers, cache.updates)
	require.Equal(t, float64(producers)*0.25, cache.data.Usage5h)
	require.Equal(t, float64(producers)*0.25, cache.data.Usage1d)
	require.Equal(t, float64(producers)*0.25, cache.data.Usage7d)
}
