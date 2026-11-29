//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type durableUsageStub struct {
	DurableImageUsageRepository
	err               error
	calls, quotaReads int
	state             *ImagePlatformQuota
	apply             func(context.Context, *ImageTaskUsage) (*UsageBillingApplyResult, error)
}

func (r *durableUsageStub) ApplyImageUsage(ctx context.Context, usage *ImageTaskUsage) (*UsageBillingApplyResult, error) {
	r.calls++
	if r.apply != nil {
		return r.apply(ctx, usage)
	}
	return &UsageBillingApplyResult{}, r.err
}
func (r *durableUsageStub) LoadImagePlatformQuota(context.Context, int64, string, time.Time, *UserPlatformQuotaCacheEntry) (*ImagePlatformQuota, error) {
	r.quotaReads++
	return r.state, r.err
}

func durableUsageFixture() *ImageTaskUsage {
	return &ImageTaskUsage{Command: &UsageBillingCommand{RequestID: "image_task:test", UserID: 1, APIKeyID: 2, AccountID: 3, APIKeyRateLimitCost: 1},
		Log: &UsageLog{RequestID: "image_task:test", UserID: 1, APIKeyID: 2, AccountID: 3}, Cost: &CostBreakdown{ActualCost: 1, TotalCost: 1}}
}

func TestDurableImageUsageOnlyInvalidatesAndRetries(t *testing.T) {
	cache := &rateLimitWorkerCache{data: &APIKeyRateLimitCacheData{Usage5h: 1}, invalidateErr: errors.New("Redis unavailable")}
	billing := &BillingCacheService{cache: cache, cacheWriteChan: make(chan cacheWriteTask, 10)}
	repo := &durableUsageStub{}
	gateway := &OpenAIGatewayService{billingCacheService: billing}
	gateway.SetImageTaskUsageRepository(repo)
	usage := durableUsageFixture()
	require.ErrorContains(t, gateway.RecordImageTaskUsage(t.Context(), usage, nil), "Redis unavailable")
	cache.invalidateErr = nil
	require.NoError(t, gateway.RecordImageTaskUsage(t.Context(), usage, nil))
	require.Equal(t, 2, repo.calls)
	require.Equal(t, 2, cache.invalidations)
	require.Zero(t, cache.updates)
	require.Empty(t, billing.cacheWriteChan, "durable billing must never enqueue a cache delta")
}

func TestDurableImageUsageFailureAndCancellationDoNotInvalidate(t *testing.T) {
	cache := &rateLimitWorkerCache{}
	repo := &durableUsageStub{err: errors.New("transaction rolled back")}
	gateway := &OpenAIGatewayService{billingCacheService: &BillingCacheService{cache: cache}}
	gateway.SetImageTaskUsageRepository(repo)
	require.ErrorContains(t, gateway.RecordImageTaskUsage(t.Context(), durableUsageFixture(), nil), "rolled back")
	require.Zero(t, cache.invalidations)
	repo.apply = func(ctx context.Context, _ *ImageTaskUsage) (*UsageBillingApplyResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, gateway.RecordImageTaskUsage(ctx, durableUsageFixture(), nil), context.DeadlineExceeded)
	require.Zero(t, cache.invalidations)
}

type strictAuthCache struct {
	authCacheStub
	deleteErr, publishErr error
}

func (c *strictAuthCache) DeleteAuthCache(context.Context, string) error { return c.deleteErr }
func (c *strictAuthCache) PublishAuthCacheInvalidation(context.Context, string) error {
	return c.publishErr
}

func TestDurableImageAuthInvalidationErrorsRemainRetryable(t *testing.T) {
	lookupErr := errors.New("key lookup failed")
	cache := &strictAuthCache{deleteErr: errors.New("delete failed"), publishErr: errors.New("publish failed")}
	keys := NewAPIKeyService(&authRepoStub{listKeysByUserID: func(context.Context, int64) ([]string, error) { return []string{"test-key"}, lookupErr }}, nil, nil, nil, nil, cache, &config.Config{})
	gateway := &OpenAIGatewayService{billingCacheService: &BillingCacheService{}}
	gateway.SetImageTaskUsageRepository(&durableUsageStub{})
	usage := durableUsageFixture()
	usage.Command.APIKeyQuotaCost = 1
	require.ErrorContains(t, gateway.RecordImageTaskUsage(t.Context(), usage, keys), "key lookup failed")
	lookupErr = nil
	err := gateway.RecordImageTaskUsage(t.Context(), usage, keys)
	require.ErrorContains(t, err, "delete failed")
	require.ErrorContains(t, err, "publish failed")
	cache.deleteErr, cache.publishErr = nil, nil
	require.NoError(t, gateway.RecordImageTaskUsage(t.Context(), usage, keys))
}

type noLimitImageQuotaCache struct{ billingCacheWorkerStub }

func (*noLimitImageQuotaCache) GetUserPlatformQuotaCache(context.Context, int64, string) (*UserPlatformQuotaCacheEntry, bool, error) {
	return &UserPlatformQuotaCacheEntry{SchemaVersion: UserPlatformQuotaCacheSchemaV1}, true, nil
}
func TestDurableImageQuotaNoLimitCacheHitAvoidsSQL(t *testing.T) {
	repo := &durableUsageStub{}
	billing := &BillingCacheService{cache: &noLimitImageQuotaCache{}, cfg: &config.Config{}, imageTaskUsageRepo: repo}
	for range 5 {
		require.NoError(t, billing.checkUserPlatformQuotaEligibility(t.Context(), 1, PlatformOpenAI))
	}
	require.Zero(t, repo.quotaReads)
}

func TestDurableImageQuotaAdmissionAddsImageComponent(t *testing.T) {
	limit := float64(10)
	for _, window := range []string{"daily", "weekly", "monthly"} {
		t.Run(window, func(t *testing.T) {
			now := time.Now()
			base := &UserPlatformQuotaCacheEntry{DailyUsageUSD: 6, WeeklyUsageUSD: 6, MonthlyUsageUSD: 6, MonthlyWindowStart: &now}
			want := ErrUserPlatformDailyQuotaExhausted
			switch window {
			case "daily":
				base.DailyLimitUSD = &limit
			case "weekly":
				base.WeeklyLimitUSD = &limit
				want = ErrUserPlatformWeeklyQuotaExhausted
			case "monthly":
				base.MonthlyLimitUSD = &limit
				want = ErrUserPlatformMonthlyQuotaExhausted
			}
			repo := &durableUsageStub{state: &ImagePlatformQuota{Base: base, DailyUsage: 4, WeeklyUsage: 4, MonthlyUsage: 4}}
			billing := &BillingCacheService{imageTaskUsageRepo: repo}
			require.ErrorIs(t, billing.checkUserPlatformQuotaEligibility(t.Context(), 1, PlatformOpenAI), want)
			require.Equal(t, float64(6), base.DailyUsageUSD, "image quota must not enter ordinary snapshots")
		})
	}
}
