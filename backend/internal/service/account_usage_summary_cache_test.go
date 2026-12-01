//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/stretchr/testify/require"
)

func TestAccountUsageService_AntigravityCachePreservesLastGoodAndAvoidsMutation(t *testing.T) {
	now := time.Now().UTC()
	resetAt := now.Add(2 * time.Hour)
	good := &UsageInfo{
		UpdatedAt: &now,
		FiveHour: &UsageProgress{
			Utilization:      42,
			ResetsAt:         &resetAt,
			RemainingSeconds: 7200,
		},
	}

	cache := NewUsageCache()
	svc := NewAccountUsageService(nil, nil, nil, nil, nil, nil, nil, cache, nil, nil)

	// 1. 写入成功缓存后，cachedAntigravityUsage 返回副本，不原地修改缓存指针
	cache.antigravityCache.Store(int64(55), &antigravityUsageCache{
		usageInfo: good,
		lastGood:  good,
		timestamp: now,
	})
	copy1, ok := svc.cachedAntigravityUsage(55, false)
	require.True(t, ok)
	require.NotSame(t, good, copy1)
	require.NotSame(t, good.FiveHour, copy1.FiveHour)

	// 2. 模拟一次探测失败覆盖缓存当前条，但保留 lastGood
	degraded := buildAntigravityDegradedUsage(errors.New("upstream 503"))
	cache.antigravityCache.Store(int64(55), &antigravityUsageCache{
		usageInfo: degraded,
		lastGood:  svc.loadPreviousAntigravityGood(55),
		timestamp: time.Now(),
	})

	// 3. 再次默认只读汇总应仍能读回之前的成功快照
	acc := &Account{ID: 55, Platform: PlatformAntigravity, Type: AccountTypeOAuth}
	peeked := svc.BuildCachedOrPassiveUsage(acc, time.Now())
	require.NotNil(t, peeked)
	require.NotNil(t, peeked.FiveHour)
	require.Equal(t, float64(42), peeked.FiveHour.Utilization)
}

func TestAccountUsageService_SyncActiveToPassiveSkipsRateLimitRecoveryForRestrictedKey(t *testing.T) {
	t.Run("restricted key does not clear fable model rate limit", func(t *testing.T) {
		repo := &fableRecoveryRepo{}
		svc := &AccountUsageService{accountRepo: repo}
		acc := newFableRecoveryAccount(anthropicFableWindowReason, nil)
		usage := &UsageInfo{SevenDayFable: &UsageProgress{Utilization: 3}}

		restrictedCtx := adminaccess.WithPrincipal(context.Background(), &adminaccess.Principal{
			Policy: adminaccess.Policy{
				Rules: []adminaccess.Rule{{Permissions: []string{"accounts.quota_summary.read"}, GroupIDs: []int64{1}, AccountTypes: []string{"oauth"}}},
			},
		})
		svc.syncActiveToPassive(restrictedCtx, acc, usage)
		require.Empty(t, repo.clearedScopes, "受限只读管理密钥不应触发模型级限流解除")
		require.True(t, acc.isRateLimitActiveForKey(anthropicFableRateLimitKey))
	})

	t.Run("full admin still clears fable model rate limit under same fixture", func(t *testing.T) {
		repo := &fableRecoveryRepo{}
		svc := &AccountUsageService{accountRepo: repo}
		acc := newFableRecoveryAccount(anthropicFableWindowReason, nil)
		usage := &UsageInfo{SevenDayFable: &UsageProgress{Utilization: 3}}

		svc.syncActiveToPassive(context.Background(), acc, usage)
		require.Equal(t, []string{anthropicFableRateLimitKey}, repo.clearedScopes)
		require.False(t, acc.isRateLimitActiveForKey(anthropicFableRateLimitKey))
	})
}
