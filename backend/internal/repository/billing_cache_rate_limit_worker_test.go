//go:build unit

package repository

import (
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestBillingRateLimitWorkerRedisConcurrentQueuedAndStoppedIncrements(t *testing.T) {
	cache, _ := newMiniRedisCache(t)
	t.Cleanup(func() { require.NoError(t, cache.rdb.Close()) })
	now := time.Now().Unix()
	require.NoError(t, cache.SetAPIKeyRateLimit(t.Context(), 9, &service.APIKeyRateLimitCacheData{
		Usage5h: 1, Usage1d: 2, Usage7d: 3, Window5h: now, Window1d: now, Window7d: now,
	}))
	svc := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, &config.Config{}, nil)
	t.Cleanup(svc.Stop)
	const jobs = 256
	start := make(chan struct{})
	var producers sync.WaitGroup
	for range jobs {
		producers.Go(func() {
			<-start
			svc.QueueUpdateAPIKeyRateLimitUsage(9, 0.25)
		})
	}
	producers.Go(func() { <-start; svc.Stop() })
	close(start)
	producers.Wait()
	svc.Stop()
	got, err := cache.GetAPIKeyRateLimit(t.Context(), 9)
	require.NoError(t, err)
	require.Equal(t, 1+jobs*0.25, got.Usage5h)
	require.Equal(t, 2+jobs*0.25, got.Usage1d)
	require.Equal(t, 3+jobs*0.25, got.Usage7d)
}
