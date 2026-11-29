//go:build integration

package repository

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestDurableImageQuotaWindowsRealRedis(t *testing.T) {
	cache := &billingCache{rdb: testRedis(t)}
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	limit := 100.0
	base := &service.UserPlatformQuotaCacheEntry{QuotaID: 1, WindowVersion: 1, SchemaVersion: service.UserPlatformQuotaCacheSchemaV1,
		DailyWindowStart: &now, WeeklyWindowStart: &now, MonthlyWindowStart: &now, DailyLimitUSD: &limit}
	_, err := cache.SyncUserPlatformQuotaWindows(ctx, 1, service.PlatformOpenAI, base, time.Hour, true)
	require.NoError(t, err)
	var wg sync.WaitGroup
	errors := make(chan error, 64)
	for range 64 {
		wg.Go(func() {
			if err := cache.IncrUserPlatformQuotaUsageCache(ctx, 1, service.PlatformOpenAI, 1, time.Hour, true); err != nil {
				errors <- err
				return
			}
			_, err := cache.SyncUserPlatformQuotaWindows(ctx, 1, service.PlatformOpenAI, base, time.Hour, true)
			errors <- err
		})
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	got, ok, err := cache.GetUserPlatformQuotaCache(ctx, 1, service.PlatformOpenAI)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, [3]float64{64, 64, 64}, [3]float64{got.DailyUsageUSD, got.WeeklyUsageUSD, got.MonthlyUsageUSD})
	require.Equal(t, &limit, got.DailyLimitUSD)
	require.Nil(t, got.MonthlyLimitUSD)

	// A subsecond reset of one window preserves concurrent usage in the other two.
	for index, window := range []string{"daily", "weekly", "monthly"} {
		_, err = cache.PopDirtyUserPlatformQuotaKeys(ctx, 10)
		require.NoError(t, err)
		reset := now.Add(time.Duration(index+1) * 100 * time.Millisecond)
		base.WindowVersion++
		switch window {
		case "daily":
			base.DailyWindowStart = &reset
		case "weekly":
			base.WeeklyWindowStart = &reset
		case "monthly":
			base.MonthlyWindowStart = &reset
		}
		got, err = cache.SyncUserPlatformQuotaWindows(ctx, 1, service.PlatformOpenAI, base, time.Hour, true)
		require.NoError(t, err)
		want := [3]float64{64, 64, 64}
		for cleared := 0; cleared <= index; cleared++ {
			want[cleared] = 0
		}
		require.Equal(t, want, [3]float64{got.DailyUsageUSD, got.WeeklyUsageUSD, got.MonthlyUsageUSD})
		dirty, err := cache.PopDirtyUserPlatformQuotaKeys(ctx, 10)
		require.NoError(t, err)
		require.Len(t, dirty, 1)
	}
	stale := *base
	stale.WindowVersion--
	_, err = cache.SyncUserPlatformQuotaWindows(ctx, 1, service.PlatformOpenAI, &stale, time.Hour, true)
	require.ErrorContains(t, err, "quota window changed")
	require.NoError(t, cache.IncrUserPlatformQuotaUsageCache(ctx, 1, service.PlatformOpenAI, 2, time.Hour, true))
	base.QuotaID, base.WindowVersion = 2, base.WindowVersion+1
	got, err = cache.SyncUserPlatformQuotaWindows(ctx, 1, service.PlatformOpenAI, base, time.Hour, false)
	require.NoError(t, err)
	require.Zero(t, got.DailyUsageUSD+got.WeeklyUsageUSD+got.MonthlyUsageUSD)
	ttl, err := cache.rdb.TTL(ctx, userPlatformQuotaCacheKey(1, service.PlatformOpenAI)).Result()
	require.NoError(t, err)
	require.Positive(t, ttl)
	require.LessOrEqual(t, ttl, time.Hour)
}

// Only the lost network reply is simulated; the increment and invalidation
// still execute against the real Redis instance.
type lostRateLimitReplyCache struct {
	service.BillingCache
	applied bool
	calls   int
}

type blockedRateLimitCache struct {
	service.BillingCache
	release chan struct{}
}

func (c *blockedRateLimitCache) UpdateAPIKeyRateLimitUsage(ctx context.Context, id int64, amount float64) error {
	if id == 8 {
		select {
		case <-c.release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return c.BillingCache.UpdateAPIKeyRateLimitUsage(ctx, id, amount)
}

func (c *lostRateLimitReplyCache) UpdateAPIKeyRateLimitUsage(ctx context.Context, id int64, amount float64) error {
	c.calls++
	if c.applied {
		if err := c.BillingCache.UpdateAPIKeyRateLimitUsage(ctx, id, amount); err != nil {
			return err
		}
	}
	return errors.New("lost rate limit update reply")
}

func TestBillingRateLimitFallbackRealRedis(t *testing.T) {
	t.Run("full queue applies overflow synchronously", func(t *testing.T) {
		cache := &billingCache{rdb: testRedis(t)}
		now := time.Now().Unix()
		require.NoError(t, cache.SetAPIKeyRateLimit(t.Context(), 9, &service.APIKeyRateLimitCacheData{Window5h: now, Window1d: now, Window7d: now}))
		wrapped := &blockedRateLimitCache{BillingCache: cache, release: make(chan struct{})}
		svc := service.NewBillingCacheService(wrapped, nil, nil, nil, nil, nil, &config.Config{}, nil)
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(wrapped.release) }) }
		t.Cleanup(func() { release(); svc.Stop() })
		// Exceed the worker pool and queue capacity through the public entrypoint.
		for range 20 {
			svc.QueueUpdateAPIKeyRateLimitUsage(8, 0.25)
		}
		for range 2048 {
			svc.QueueUpdateAPIKeyRateLimitUsage(9, 0.25)
		}
		got, err := cache.GetAPIKeyRateLimit(t.Context(), 9)
		require.NoError(t, err)
		require.Positive(t, got.Usage5h, "overflow must reach Redis while queued workers are blocked")
		release()
		svc.Stop()
		got, err = cache.GetAPIKeyRateLimit(t.Context(), 9)
		require.NoError(t, err)
		require.Equal(t, [3]float64{512, 512, 512}, [3]float64{got.Usage5h, got.Usage1d, got.Usage7d})
	})
	t.Run("queued and stopped concurrent producers", func(t *testing.T) {
		cache := &billingCache{rdb: testRedis(t)}
		now := time.Now().Unix()
		require.NoError(t, cache.SetAPIKeyRateLimit(t.Context(), 9, &service.APIKeyRateLimitCacheData{Usage5h: 1, Usage1d: 2, Usage7d: 3, Window5h: now, Window1d: now, Window7d: now}))
		svc := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, &config.Config{}, nil)
		t.Cleanup(svc.Stop)
		start := make(chan struct{})
		var workers sync.WaitGroup
		for range 256 {
			workers.Go(func() { <-start; svc.QueueUpdateAPIKeyRateLimitUsage(9, 0.25) })
		}
		workers.Go(func() { <-start; svc.Stop() })
		close(start)
		workers.Wait()
		svc.Stop()
		// The stopped queue must complete its fallback before returning.
		svc.QueueUpdateAPIKeyRateLimitUsage(9, 0.5)
		got, err := cache.GetAPIKeyRateLimit(t.Context(), 9)
		require.NoError(t, err)
		require.Equal(t, [3]float64{65.5, 66.5, 67.5}, [3]float64{got.Usage5h, got.Usage1d, got.Usage7d})
	})
	for _, applied := range []bool{false, true} {
		name := "error before apply"
		if applied {
			name = "reply lost after apply"
		}
		t.Run(name, func(t *testing.T) {
			cache := &billingCache{rdb: testRedis(t)}
			now := time.Now().Unix()
			require.NoError(t, cache.SetAPIKeyRateLimit(t.Context(), 9, &service.APIKeyRateLimitCacheData{Window5h: now, Window1d: now, Window7d: now}))
			wrapped := &lostRateLimitReplyCache{BillingCache: cache, applied: applied}
			svc := service.NewBillingCacheService(wrapped, nil, nil, nil, nil, nil, &config.Config{}, nil)
			svc.Stop()
			svc.QueueUpdateAPIKeyRateLimitUsage(9, 0.25)
			require.Equal(t, 1, wrapped.calls, "an ambiguous increment must not be retried")
			_, err := cache.GetAPIKeyRateLimit(t.Context(), 9)
			require.ErrorIs(t, err, redis.Nil, "the stale counter must be invalidated")
		})
	}
}

func TestInflightReservationRealRedis(t *testing.T) {
	cache := &billingCache{rdb: testRedis(t)}
	cfg := &config.Config{}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 1}
	svc := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(svc.Stop)
	ctx := t.Context()
	user := &service.User{ID: 42}
	require.NoError(t, cache.SetUserBalance(ctx, user.ID, 1))
	reservations := make(chan *service.InflightReservation, 20)
	errors := make(chan error, 20)
	var workers sync.WaitGroup
	for range 20 {
		workers.Go(func() {
			reservation, err := svc.ReserveInflight(ctx, user, nil, nil, 0.3)
			if err != nil {
				errors <- err
				return
			}
			t.Cleanup(reservation.Release)
			reservations <- reservation
		})
	}
	workers.Wait()
	close(reservations)
	close(errors)
	require.Len(t, reservations, 3)
	for err := range errors {
		require.ErrorIs(t, err, service.ErrInsufficientBalance)
	}
	for reservation := range reservations {
		reservation.Release()
		reservation.Release()
	}
	require.Zero(t, inflightCount(t, cache, user.ID))

	reservation, err := svc.ReserveInflight(ctx, user, nil, nil, 0.9)
	require.NoError(t, err)
	t.Cleanup(reservation.Release)
	done := reservation.AcquireDurable()
	reservation.HandlerDone()
	// Hold beyond the initial TTL to exercise renewal in the real sorted set.
	time.Sleep(1500 * time.Millisecond)
	_, err = svc.ReserveInflight(ctx, user, nil, nil, 0.9)
	require.ErrorIs(t, err, service.ErrInsufficientBalance)
	require.NoError(t, cache.DeductUserBalance(ctx, user.ID, 0.9))
	done()
	require.Zero(t, inflightCount(t, cache, user.ID))

	zkey, hkey := billingInflightKeys(user.ID)
	require.NoError(t, cache.rdb.ZAdd(ctx, zkey, redis.Z{Score: float64(time.Now().Add(-time.Second).UnixMilli()), Member: "expired"}).Err())
	require.NoError(t, cache.rdb.HSet(ctx, hkey, "expired", "0.5").Err())
	renewed, err := cache.RenewInflightBalance(ctx, user.ID, "expired", time.Minute)
	require.NoError(t, err)
	require.False(t, renewed)
	require.Zero(t, inflightCount(t, cache, user.ID))

	others, err := cache.ReserveInflightScope(ctx, "apikey:9", "first", 0.3, time.Minute)
	require.NoError(t, err)
	require.Zero(t, others)
	others, err = cache.ReserveInflightScope(ctx, "apikey:9", "second", 0.2, time.Minute)
	require.NoError(t, err)
	require.Equal(t, 0.3, others)
	require.NoError(t, cache.ReleaseInflightScope(ctx, "apikey:9", "first"))
	require.NoError(t, cache.ReleaseInflightScope(ctx, "apikey:9", "second"))

	// A different instance releases the frozen reservation after recovery.
	require.NoError(t, cache.SetUserBalance(ctx, user.ID, 100))
	reservation, err = svc.ReserveFixedCharge(ctx, user, &service.APIKey{ID: 9, UserID: user.ID, Quota: 1}, nil, nil, 0.9)
	require.NoError(t, err)
	snapshot := reservation.Snapshot()
	done = reservation.AcquireDurable()
	reservation.HandlerDone()
	reservation.DetachForRecovery()
	done()
	require.Equal(t, int64(1), inflightCount(t, cache, user.ID), "late local references must not release handed-off reservations")
	require.NoError(t, svc.ReleaseRecoveredInflight(ctx, snapshot))
	require.NoError(t, svc.ReleaseRecoveredInflight(ctx, snapshot))
	require.Zero(t, inflightCount(t, cache, user.ID))
	scopeKey, _ := billingInflightScopeKeys("apikey:9")
	remaining, err := cache.rdb.ZCard(ctx, scopeKey).Result()
	require.NoError(t, err)
	require.Zero(t, remaining)
}
