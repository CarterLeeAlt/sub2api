//go:build unit

package repository

import (
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestDurableImageQuotaWindowsPreserveConcurrentOrdinaryUsage(t *testing.T) {
	cache, _ := newMiniRedisCache(t)
	now := time.Now().UTC().Truncate(time.Second)
	base := &service.UserPlatformQuotaCacheEntry{QuotaID: 1, WindowVersion: 1, SchemaVersion: service.UserPlatformQuotaCacheSchemaV1, DailyWindowStart: &now, WeeklyWindowStart: &now, MonthlyWindowStart: &now}
	_, err := cache.SyncUserPlatformQuotaWindows(t.Context(), 1, service.PlatformOpenAI, base, time.Hour, true)
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			require.NoError(t, cache.IncrUserPlatformQuotaUsageCache(t.Context(), 1, service.PlatformOpenAI, 1, time.Hour, true))
			_, err := cache.SyncUserPlatformQuotaWindows(t.Context(), 1, service.PlatformOpenAI, base, time.Hour, true)
			require.NoError(t, err)
		})
	}
	wg.Wait()
	got, _, err := cache.GetUserPlatformQuotaCache(t.Context(), 1, service.PlatformOpenAI)
	require.NoError(t, err)
	require.Equal(t, float64(64), got.DailyUsageUSD)
	require.Equal(t, float64(64), got.MonthlyUsageUSD)
	// A reset within the same Unix second must still reset exactly its own window.
	reset := now.Add(100 * time.Millisecond)
	_, err = cache.PopDirtyUserPlatformQuotaKeys(t.Context(), 10)
	require.NoError(t, err)
	base.WindowVersion = 2
	base.DailyWindowStart = &reset
	got, err = cache.SyncUserPlatformQuotaWindows(t.Context(), 1, service.PlatformOpenAI, base, time.Hour, true)
	require.NoError(t, err)
	require.Zero(t, got.DailyUsageUSD)
	require.Equal(t, float64(64), got.MonthlyUsageUSD)
	dirty, err := cache.PopDirtyUserPlatformQuotaKeys(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, dirty, 1, "a discarded older snapshot must be replaced with a fresh ordinary-usage snapshot")
	base.WindowVersion = 1
	_, err = cache.SyncUserPlatformQuotaWindows(t.Context(), 1, service.PlatformOpenAI, base, time.Hour, true)
	require.ErrorContains(t, err, "quota window changed")
	base.QuotaID = 2
	base.WindowVersion = 3
	got, err = cache.SyncUserPlatformQuotaWindows(t.Context(), 1, service.PlatformOpenAI, base, time.Hour, true)
	require.NoError(t, err)
	require.Zero(t, got.MonthlyUsageUSD, "recreating an allocation must reset usage even within the same window")
}
