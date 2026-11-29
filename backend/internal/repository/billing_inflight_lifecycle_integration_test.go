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

func TestInflightScopeRenewalRealRedis(t *testing.T) {
	cache := &billingCache{rdb: testRedis(t)}
	ctx := t.Context()
	for _, scope := range []string{"sub:27", "apikey:27"} {
		t.Run(scope, func(t *testing.T) {
			zkey, hkey := billingInflightScopeKeys(scope)
			pending, err := cache.ReserveInflightScope(ctx, scope, "live", 0.9, time.Second)
			require.NoError(t, err)
			require.Zero(t, pending)
			before, err := cache.rdb.ZScore(ctx, zkey, "live").Result()
			require.NoError(t, err)
			renewed, err := cache.RenewInflightScope(ctx, scope, "live", 10*time.Second)
			require.NoError(t, err)
			require.True(t, renewed)
			after, err := cache.rdb.ZScore(ctx, zkey, "live").Result()
			require.NoError(t, err)
			require.Greater(t, after, before)
			for _, key := range []string{zkey, hkey} {
				ttl, err := cache.rdb.PTTL(ctx, key).Result()
				require.NoError(t, err)
				require.Greater(t, ttl, 8*time.Second)
				require.NoError(t, cache.rdb.PExpire(ctx, key, time.Hour).Err())
			}
			renewed, err = cache.RenewInflightScope(ctx, scope, "live", time.Minute)
			require.NoError(t, err)
			require.True(t, renewed)
			for _, key := range []string{zkey, hkey} {
				ttl, err := cache.rdb.PTTL(ctx, key).Result()
				require.NoError(t, err)
				require.Greater(t, ttl, 59*time.Minute, "renew cannot shorten another member's key TTL")
			}
			require.NoError(t, cache.ReleaseInflightScope(ctx, scope, "live"))
			renewed, err = cache.RenewInflightScope(ctx, scope, "live", time.Minute)
			require.NoError(t, err)
			require.False(t, renewed, "release must not be undone by a late renew")
			require.NoError(t, cache.rdb.ZAdd(ctx, zkey, redis.Z{Score: float64(time.Now().Add(-time.Second).UnixMilli()), Member: "stale"}).Err())
			require.NoError(t, cache.rdb.HSet(ctx, hkey, "stale", "0.9").Err())
			renewed, err = cache.RenewInflightScope(ctx, scope, "stale", time.Minute)
			require.NoError(t, err)
			require.False(t, renewed, "expired members cannot be revived")
			require.Zero(t, cache.rdb.ZCard(ctx, zkey).Val())
			amounts, err := cache.rdb.HGetAll(ctx, hkey).Result()
			require.NoError(t, err)
			require.Empty(t, amounts)
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			_, err = cache.RenewInflightScope(canceled, scope, "missing", time.Minute)
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestInflightScopeConcurrentRenewReleaseRealRedis(t *testing.T) {
	cache := &billingCache{rdb: testRedis(t)}
	ctx := t.Context()
	const scope = "apikey:29"
	_, err := cache.ReserveInflightScope(ctx, scope, "request", 0.9, time.Minute)
	var wg sync.WaitGroup
	results := make(chan error, 64)
	require.NoError(t, err)
	for i := range 64 {
		wg.Go(func() {
			if i%2 == 0 {
				_, err := cache.RenewInflightScope(ctx, scope, "request", time.Minute)
				results <- err
			} else {
				results <- cache.ReleaseInflightScope(ctx, scope, "request")
			}
		})
	}
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	zkey, hkey := billingInflightScopeKeys(scope)
	require.Zero(t, cache.rdb.ZCard(ctx, zkey).Val())
	amounts, err := cache.rdb.HGetAll(ctx, hkey).Result()
	require.NoError(t, err)
	require.Empty(t, amounts)
}

func TestInflightQueuedAdmissionRealRedis(t *testing.T) {
	for _, kind := range []string{"balance", "fixed_balance", "apikey", "subscription", "subscription_apikey"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			cache := &billingCache{rdb: testRedis(t)}
			ctx := t.Context()
			cfg := &config.Config{}
			cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 1}
			billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
			defer billing.Stop()
			user := &service.User{ID: 41}
			var key *service.APIKey
			var group *service.Group
			var subscription *service.UserSubscription
			balance := 1.0
			wantErr := service.ErrInsufficientBalance
			if kind == "apikey" || kind == "subscription_apikey" {
				balance = 100
				key = &service.APIKey{ID: 27, UserID: user.ID, Quota: 1}
				wantErr = service.ErrAPIKeyQuotaExhausted
			}
			if kind == "subscription" || kind == "subscription_apikey" {
				limit := 1.0
				group = &service.Group{ID: 11, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: &limit}
				subscription = &service.UserSubscription{ID: 27}
				require.NoError(t, cache.SetSubscriptionCache(ctx, user.ID, group.ID, &service.SubscriptionCacheData{Status: service.StatusActive, ExpiresAt: time.Now().Add(time.Hour)}))
				wantErr = service.ErrDailyLimitExceeded
			}
			require.NoError(t, cache.SetUserBalance(ctx, user.ID, balance))
			reserve := func(amount float64) (*service.InflightReservation, error) {
				if kind == "balance" {
					return billing.ReserveInflight(ctx, user, nil, nil, amount)
				}
				return billing.ReserveFixedCharge(ctx, user, key, group, subscription, amount)
			}
			res, err := reserve(0.9)
			require.NoError(t, err)
			require.NotNil(t, res)
			defer res.Release()
			snapshot := res.Snapshot()
			var pairs [][2]string
			if subscription == nil {
				zkey, hkey := billingInflightKeys(user.ID)
				pairs = append(pairs, [2]string{zkey, hkey})
			}
			for _, scope := range snapshot.Scopes {
				zkey, hkey := billingInflightScopeKeys(scope)
				pairs = append(pairs, [2]string{zkey, hkey})
			}
			assertHeld := func() {
				for _, pair := range pairs {
					score, err := cache.rdb.ZScore(ctx, pair[0], snapshot.RequestID).Result()
					require.NoError(t, err)
					require.Greater(t, score, float64(time.Now().UnixMilli()))
					require.Equal(t, "0.9", cache.rdb.HGet(ctx, pair[1], snapshot.RequestID).Val())
				}
			}
			// Spend a TTL in the handler, then queue billing for another two TTLs.
			time.Sleep(1200 * time.Millisecond)
			pool := service.NewUsageRecordWorkerPoolWithOptions(service.UsageRecordWorkerPoolOptions{WorkerCount: 1, QueueSize: 1, TaskTimeout: 10 * time.Second})
			defer pool.Stop()
			started, unblock := make(chan struct{}), make(chan struct{})
			defer close(unblock)
			require.Equal(t, service.UsageRecordSubmitModeEnqueued, pool.Submit(func(context.Context) { close(started); <-unblock }))
			<-started
			done := res.Acquire()
			settled := make(chan error, 1)
			require.Equal(t, service.UsageRecordSubmitModeEnqueued, pool.Submit(func(ctx context.Context) {
				defer done()
				var err error
				if subscription == nil {
					err = cache.DeductUserBalance(ctx, user.ID, 0.9)
				} else {
					err = cache.SetSubscriptionCache(ctx, user.ID, group.ID, &service.SubscriptionCacheData{Status: service.StatusActive, ExpiresAt: time.Now().Add(time.Hour), DailyUsage: 0.9})
				}
				if key != nil {
					key.QuotaUsed = 0.9
				}
				settled <- err
			}))
			res.HandlerDone()
			time.Sleep(2200 * time.Millisecond)
			require.Equal(t, uint64(1), pool.Stats().WaitingTasks)
			next, err := reserve(0.9)
			defer next.Release()
			require.ErrorIs(t, err, wantErr, "queued costs must remain visible to admission")
			assertHeld()
			unblock <- struct{}{}
			pool.Stop()
			require.NoError(t, <-settled)
			for _, pair := range pairs {
				require.Zero(t, cache.rdb.ZCard(ctx, pair[0]).Val())
				amounts, err := cache.rdb.HGetAll(ctx, pair[1]).Result()
				require.NoError(t, err)
				require.Empty(t, amounts)
			}
			remaining, err := reserve(0.05)
			require.NoError(t, err, "released reservations must not hold remaining credit hostage")
			remaining.HandlerDone()
		})
	}
}

func TestInflightScopeRenewErrorRealRedis(t *testing.T) {
	cache := &billingCache{rdb: testRedis(t)}
	zkey, _ := billingInflightScopeKeys("sub:31")
	require.NoError(t, cache.rdb.Set(t.Context(), zkey, "wrong type", time.Minute).Err())
	_, err := cache.RenewInflightScope(t.Context(), "sub:31", "request", time.Minute)
	require.Error(t, err)
	require.False(t, errors.Is(err, redis.Nil))
	require.Contains(t, err.Error(), "WRONGTYPE")
}

func TestInflightScopeRecoveryRealRedis(t *testing.T) {
	cache := &billingCache{rdb: testRedis(t)}
	cfg := &config.Config{}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 1}
	billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
	defer billing.Stop()
	user := &service.User{ID: 51}
	key := &service.APIKey{ID: 37, UserID: user.ID, Quota: 1}
	require.NoError(t, cache.SetUserBalance(t.Context(), user.ID, 1))
	res, err := billing.ReserveFixedCharge(t.Context(), user, key, nil, nil, 0.9)
	require.NoError(t, err)
	defer res.Release()
	snapshot := res.Snapshot()
	require.Equal(t, []string{"apikey:37"}, snapshot.Scopes)
	done := res.AcquireDurable()
	res.HandlerDone()
	time.Sleep(1200 * time.Millisecond)
	res.DetachForRecovery()
	done()
	res.HandlerDone()
	res.Release()
	zkey, hkey := billingInflightKeys(user.ID)
	scopeZkey, scopeHkey := billingInflightScopeKeys(snapshot.Scopes[0])
	for _, key := range []string{zkey, scopeZkey} {
		score, err := cache.rdb.ZScore(t.Context(), key, snapshot.RequestID).Result()
		require.NoError(t, err, "handoff must preserve every reservation dimension")
		require.Greater(t, score, float64(time.Now().UnixMilli()))
	}
	require.NoError(t, billing.ReleaseRecoveredInflight(t.Context(), snapshot))
	for _, key := range []string{zkey, hkey, scopeZkey, scopeHkey} {
		count, err := cache.rdb.Exists(t.Context(), key).Result()
		require.NoError(t, err)
		require.Zero(t, count, "recovery releases the original request's balance and scopes")
	}
}
