//go:build integration

package repository

import (
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestImageTaskQuotaMigrationUpgrade(t *testing.T) {
	db := imageCompletionTestDB(t)
	ctx := t.Context()
	_, err := db.ExecContext(ctx, "CREATE TABLE user_platform_quotas(id bigint PRIMARY KEY); INSERT INTO user_platform_quotas VALUES(1),(2)")
	require.NoError(t, err)
	migration, err := migrations.FS.ReadFile("263_image_task_platform_quota.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	var legacy int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM user_platform_quotas WHERE window_version=0").Scan(&legacy))
	require.Equal(t, 2, legacy, "existing allocations start at the adoption version")
	var first, second int64
	require.NoError(t, db.QueryRowContext(ctx, "INSERT INTO user_platform_quotas(id) VALUES(3) RETURNING window_version").Scan(&first))
	require.NoError(t, db.QueryRowContext(ctx, "INSERT INTO user_platform_quotas(id) VALUES(4) RETURNING window_version").Scan(&second))
	require.Positive(t, first)
	require.Greater(t, second, first)
	insert := "INSERT INTO image_task_platform_quota_usage(request_id,api_key_id,quota_id,amount,created_at) VALUES($1,$2,$3,$4,now())"
	for _, amount := range []float64{0, -1} {
		_, err = db.ExecContext(ctx, insert, "invalid", 1, 3, amount)
		require.ErrorContains(t, err, "check constraint")
	}
	_, err = db.ExecContext(ctx, insert, "missing", 1, 999, 1)
	require.ErrorContains(t, err, "foreign key constraint")
	_, err = db.ExecContext(ctx, insert, "receipt", 1, 3, 1.25)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, "receipt", 1, 4, 1.25)
	require.ErrorContains(t, err, "duplicate key")
	_, err = db.ExecContext(ctx, insert, "receipt", 2, 4, 1.25)
	require.NoError(t, err, "the dedup identity includes the API key")
	_, err = db.ExecContext(ctx, "DELETE FROM user_platform_quotas WHERE id=3")
	require.NoError(t, err)
	var remaining int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM image_task_platform_quota_usage").Scan(&remaining))
	require.Equal(t, 1, remaining, "deleting one allocation only cascades its own events")
}

func TestImageTaskQuotaAdminResetAllWindows(t *testing.T) {
	for index, window := range []string{"daily", "weekly", "monthly"} {
		t.Run(window, func(t *testing.T) {
			ctx := t.Context()
			client := testEntClient(t)
			quota := NewUserPlatformQuotaRepository(client)
			userID := mustCreateUserForQuota(t, client)
			cleanupImageTaskFixtureSQL(t, "DELETE FROM users WHERE id=$1", userID)
			limit := 100.0
			require.NoError(t, quota.UpsertForUser(ctx, userID, []UserPlatformQuotaRecord{{Platform: service.PlatformOpenAI, DailyLimitUSD: &limit, WeeklyLimitUSD: &limit, MonthlyLimitUSD: &limit}}))
			durable := NewDurableImageUsageRepository(integrationDB)
			// Fixed microsecond timestamps exercise the inclusive SQL reset boundary.
			now := time.Date(2026, 11, 25, 12, 0, 0, 100000, time.UTC)
			state, err := durable.LoadImagePlatformQuota(ctx, userID, service.PlatformOpenAI, now.Add(-time.Second), nil)
			require.NoError(t, err)
			base := state.Base
			snapshot := UserPlatformQuotaSnapshot{UserID: userID, Platform: service.PlatformOpenAI, WindowVersion: base.WindowVersion,
				DailyUsageUSD: 7, WeeklyUsageUSD: 8, MonthlyUsageUSD: 9, DailyWindowStart: *base.DailyWindowStart, WeeklyWindowStart: *base.WeeklyWindowStart, MonthlyWindowStart: *base.MonthlyWindowStart}
			require.NoError(t, quota.BatchSnapshotUsage(ctx, []UserPlatformQuotaSnapshot{snapshot}, now))
			for i := range 3 {
				_, err = integrationDB.ExecContext(ctx, `INSERT INTO image_task_platform_quota_usage(request_id,api_key_id,quota_id,amount,created_at)
				VALUES($1,1,$2,$3,$4)`, fmt.Sprintf("admin-reset-%d-%d", userID, i), base.QuotaID, i+1, now.Add(time.Duration(i-1)*time.Microsecond))
				require.NoError(t, err)
			}
			listed, err := quota.ListByUser(ctx, userID)
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.Equal(t, [3]float64{13, 14, 15}, [3]float64{listed[0].DailyUsageUSD, listed[0].WeeklyUsageUSD, listed[0].MonthlyUsageUSD})
			require.NoError(t, quota.ResetExpiredWindow(ctx, userID, service.PlatformOpenAI, window, now))
			require.NoError(t, quota.BatchSnapshotUsage(ctx, []UserPlatformQuotaSnapshot{snapshot}, now.Add(time.Second)))
			state, err = durable.LoadImagePlatformQuota(ctx, userID, service.PlatformOpenAI, now.Add(time.Second), nil)
			require.NoError(t, err)
			require.Greater(t, state.Base.WindowVersion, snapshot.WindowVersion)
			want := [3]float64{13, 14, 15}
			want[index] = 5 // The event before the reset is excluded; at/after are included.
			require.Equal(t, want, [3]float64{state.Base.DailyUsageUSD + state.DailyUsage, state.Base.WeeklyUsageUSD + state.WeeklyUsage, state.Base.MonthlyUsageUSD + state.MonthlyUsage})
			listed, err = quota.ListByUser(ctx, userID)
			require.NoError(t, err)
			require.Len(t, listed, 1)
			require.Equal(t, want, [3]float64{listed[0].DailyUsageUSD, listed[0].WeeklyUsageUSD, listed[0].MonthlyUsageUSD}, "the admin display agrees with admission's durable totals")
			ordinary, err := quota.GetByUserPlatform(ctx, userID, service.PlatformOpenAI)
			require.NoError(t, err)
			ordinaryWant := [3]float64{7, 8, 9}
			ordinaryWant[index] = 0
			require.Equal(t, ordinaryWant, [3]float64{ordinary.DailyUsageUSD, ordinary.WeeklyUsageUSD, ordinary.MonthlyUsageUSD}, "Redis snapshots must not include durable image money")
			require.NoError(t, quota.IncrementUsageWithReset(ctx, userID, service.PlatformOpenAI, 0.5, now.Add(time.Second)))
			listed, err = quota.ListByUser(ctx, userID)
			require.NoError(t, err)
			for i := range want {
				want[i] += 0.5
			}
			require.Equal(t, want, [3]float64{listed[0].DailyUsageUSD, listed[0].WeeklyUsageUSD, listed[0].MonthlyUsageUSD}, "ordinary usage must preserve the admin reset boundary")
		})
	}
}
