//go:build integration

package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Committed billing fixtures must clean up their own rows: integration tests
// share the harness database, including dashboard aggregation tests.
func cleanupImageTaskFixtureSQL(t *testing.T, query string, args ...any) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := integrationDB.ExecContext(ctx, query, args...)
		require.NoError(t, err, "clean up committed image task fixture")
	})
}

func TestDurableImageUsageRepository(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, ApplyMigrations(ctx, integrationDB))
	client := testEntClient(t)
	repo := NewDurableImageUsageRepository(integrationDB)
	quota := NewUserPlatformQuotaRepository(client)
	fixture := func(t *testing.T) *service.ImageTaskUsage {
		user := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.test", PasswordHash: "hash", Balance: 100})
		// User deletion cascades to keys, receipts, subscriptions and both quota components.
		cleanupImageTaskFixtureSQL(t, "DELETE FROM users WHERE id=$1", user.ID)
		key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: uuid.NewString(), Name: "image"})
		cleanupImageTaskFixtureSQL(t, "DELETE FROM usage_billing_dedup WHERE api_key_id=$1", key.ID)
		cleanupImageTaskFixtureSQL(t, "DELETE FROM usage_billing_dedup_archive WHERE api_key_id=$1", key.ID)
		account := mustCreateAccount(t, client, &service.Account{Name: uuid.NewString(), Type: service.AccountTypeAPIKey, Platform: service.PlatformOpenAI})
		cleanupImageTaskFixtureSQL(t, "DELETE FROM accounts WHERE id=$1", account.ID)
		limit := float64(10)
		require.NoError(t, quota.UpsertForUser(ctx, user.ID, []UserPlatformQuotaRecord{{UserID: user.ID, Platform: service.PlatformOpenAI, DailyLimitUSD: &limit, WeeklyLimitUSD: &limit, MonthlyLimitUSD: &limit}}))
		id := "image_task:" + uuid.NewString()
		return &service.ImageTaskUsage{Command: &service.UsageBillingCommand{RequestID: id, UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, AccountType: service.AccountTypeAPIKey, Model: "gpt-image-2", BalanceCost: 1.25, APIKeyQuotaCost: 1.25, APIKeyRateLimitCost: 1.25},
			Log: &service.UsageLog{RequestID: id, UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, Model: "gpt-image-2", ActualCost: 1.25, TotalCost: 1.25, CreatedAt: time.Now()}, Cost: &service.CostBreakdown{ActualCost: 1.25, TotalCost: 1.25}, Platform: service.PlatformOpenAI}
	}
	check := func(t *testing.T, usage *service.ImageTaskUsage, wantBalance, wantKey, wantQuota float64, wantReceipts int) {
		t.Helper()
		var balance, keyUsage, quotaUsage float64
		var receipts int
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT balance FROM users WHERE id=$1", usage.Command.UserID).Scan(&balance))
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT usage_5h FROM api_keys WHERE id=$1", usage.Command.APIKeyID).Scan(&keyUsage))
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COALESCE(SUM(amount),0) FROM image_task_platform_quota_usage WHERE request_id=$1", usage.Command.RequestID).Scan(&quotaUsage))
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM usage_logs WHERE request_id=$1", usage.Command.RequestID).Scan(&receipts))
		require.Equal(t, wantBalance, balance)
		require.Equal(t, wantKey, keyUsage)
		require.Equal(t, wantQuota, quotaUsage)
		require.Equal(t, wantReceipts, receipts)
	}

	t.Run("concurrent duplicates commit exactly once", func(t *testing.T) {
		usage := fixture(t)
		var wg sync.WaitGroup
		errors := make(chan error, 12)
		for range 12 {
			wg.Go(func() { _, err := repo.ApplyImageUsage(ctx, usage); errors <- err })
		}
		wg.Wait()
		close(errors)
		for err := range errors {
			require.NoError(t, err)
		}
		check(t, usage, 98.75, 1.25, 1.25, 1)
		conflict := *usage
		command := *usage.Command
		command.BalanceCost = 2
		command.RequestFingerprint = ""
		conflict.Command = &command
		_, err := repo.ApplyImageUsage(ctx, &conflict)
		require.ErrorIs(t, err, service.ErrUsageBillingRequestConflict)
		check(t, usage, 98.75, 1.25, 1.25, 1)
	})

	t.Run("receipt failure rolls back money quota and dedup", func(t *testing.T) {
		usage := fixture(t)
		// A real SQL failure after account updates proves the shared transaction.
		_, err := integrationDB.ExecContext(ctx, `CREATE FUNCTION reject_image_receipt() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'receipt offline'; END $$;
			 CREATE TRIGGER reject_image_receipt BEFORE INSERT ON usage_logs FOR EACH ROW EXECUTE FUNCTION reject_image_receipt()`)
		require.NoError(t, err)
		cleanupImageTaskFixtureSQL(t, "DROP TRIGGER IF EXISTS reject_image_receipt ON usage_logs; DROP FUNCTION IF EXISTS reject_image_receipt()")
		_, applyErr := repo.ApplyImageUsage(ctx, usage)
		_, err = integrationDB.ExecContext(ctx, `DROP TRIGGER reject_image_receipt ON usage_logs; DROP FUNCTION reject_image_receipt()`)
		require.NoError(t, err)
		require.ErrorContains(t, applyErr, "receipt offline")
		check(t, usage, 100, 0, 0, 0)
		var dedup int
		require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT count(*) FROM usage_billing_dedup WHERE request_id=$1", usage.Command.RequestID).Scan(&dedup))
		require.Zero(t, dedup)
		_, err = repo.ApplyImageUsage(ctx, usage)
		require.NoError(t, err)
		check(t, usage, 98.75, 1.25, 1.25, 1)
	})

	t.Run("SQL row lock honors cancellation", func(t *testing.T) {
		usage := fixture(t)
		blocker, err := integrationDB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = blocker.Rollback() }()
		_, err = blocker.ExecContext(ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE", usage.Command.UserID)
		require.NoError(t, err)
		limited, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, err = repo.ApplyImageUsage(limited, usage)
		require.Error(t, err)
		require.Less(t, time.Since(started), time.Second)
		require.NoError(t, blocker.Rollback())
		check(t, usage, 100, 0, 0, 0)
		_, err = repo.ApplyImageUsage(ctx, usage)
		require.NoError(t, err)
	})

	t.Run("platform quota failure rolls back receipt and money", func(t *testing.T) {
		usage := fixture(t)
		_, err := integrationDB.ExecContext(ctx, `CREATE FUNCTION reject_image_quota() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'quota offline'; END $$;
			 CREATE TRIGGER reject_image_quota BEFORE INSERT ON image_task_platform_quota_usage FOR EACH ROW EXECUTE FUNCTION reject_image_quota()`)
		require.NoError(t, err)
		cleanupImageTaskFixtureSQL(t, "DROP TRIGGER IF EXISTS reject_image_quota ON image_task_platform_quota_usage; DROP FUNCTION IF EXISTS reject_image_quota()")
		_, applyErr := repo.ApplyImageUsage(ctx, usage)
		_, err = integrationDB.ExecContext(ctx, `DROP TRIGGER reject_image_quota ON image_task_platform_quota_usage; DROP FUNCTION reject_image_quota()`)
		require.NoError(t, err)
		require.ErrorContains(t, applyErr, "quota offline")
		check(t, usage, 100, 0, 0, 0)
		_, err = repo.ApplyImageUsage(ctx, usage)
		require.NoError(t, err)
		check(t, usage, 98.75, 1.25, 1.25, 1)
	})

	for _, mode := range []string{"simple", "simple-key", "subscription", "zero"} {
		t.Run(mode, func(t *testing.T) {
			usage := fixture(t)
			wantBalance, wantKey := float64(100), float64(0)
			switch mode {
			case "simple":
				usage.SimpleMode = true
			case "simple-key":
				usage.SimpleModeKeyRateLimitOnly = true
				usage.Command.BalanceCost = 0
				usage.Command.APIKeyQuotaCost = 0
				wantKey = 1.25
			case "zero":
				usage.Command.BalanceCost = 0
				usage.Command.APIKeyQuotaCost = 0
				usage.Command.APIKeyRateLimitCost = 0
				usage.Log.ActualCost = 0
				usage.Cost.ActualCost = 0
			case "subscription":
				group := mustCreateGroup(t, client, &service.Group{Name: uuid.NewString(), Platform: service.PlatformOpenAI, SubscriptionType: service.SubscriptionTypeSubscription})
				cleanupImageTaskFixtureSQL(t, "DELETE FROM groups WHERE id=$1", group.ID)
				sub := mustCreateSubscription(t, client, &service.UserSubscription{UserID: usage.Command.UserID, GroupID: group.ID})
				usage.SubscriptionBilling = true
				usage.Command.BalanceCost = 0
				usage.Command.SubscriptionID = &sub.ID
				usage.Command.SubscriptionCost = 1.25
				usage.Log.GroupID = &group.ID
				usage.Log.SubscriptionID = &sub.ID
				wantKey = 1.25
			}
			_, err := repo.ApplyImageUsage(ctx, usage)
			require.NoError(t, err)
			_, err = repo.ApplyImageUsage(ctx, usage)
			require.NoError(t, err)
			check(t, usage, wantBalance, wantKey, 0, 1)
		})
	}

	t.Run("ordinary snapshots cannot erase image quota and reset fences old snapshots", func(t *testing.T) {
		usage := fixture(t)
		_, err := repo.ApplyImageUsage(ctx, usage)
		require.NoError(t, err)
		state, err := repo.LoadImagePlatformQuota(ctx, usage.Command.UserID, usage.Platform, time.Now(), nil)
		require.NoError(t, err)
		require.Equal(t, 1.25, state.MonthlyUsage)
		base := state.Base
		snapshot := UserPlatformQuotaSnapshot{UserID: usage.Command.UserID, Platform: usage.Platform, DailyUsageUSD: 2, WeeklyUsageUSD: 2, MonthlyUsageUSD: 2,
			DailyWindowStart: *base.DailyWindowStart, WeeklyWindowStart: *base.WeeklyWindowStart, MonthlyWindowStart: *base.MonthlyWindowStart, WindowVersion: base.WindowVersion}
		require.NoError(t, quota.BatchSnapshotUsage(ctx, []UserPlatformQuotaSnapshot{snapshot}, time.Now()))
		state, err = repo.LoadImagePlatformQuota(ctx, usage.Command.UserID, usage.Platform, time.Now(), nil)
		require.NoError(t, err)
		require.Equal(t, 3.25, state.Base.MonthlyUsageUSD+state.MonthlyUsage)
		listed, err := quota.ListByUser(ctx, usage.Command.UserID)
		require.NoError(t, err)
		require.Len(t, listed, 1)
		require.Equal(t, 3.25, listed[0].MonthlyUsageUSD)
		reset := time.Now().UTC()
		require.NoError(t, quota.ResetExpiredWindow(ctx, usage.Command.UserID, usage.Platform, "monthly", reset))
		require.NoError(t, quota.BatchSnapshotUsage(ctx, []UserPlatformQuotaSnapshot{snapshot}, time.Now()))
		state, err = repo.LoadImagePlatformQuota(ctx, usage.Command.UserID, usage.Platform, time.Now(), nil)
		require.NoError(t, err)
		require.Zero(t, state.Base.MonthlyUsageUSD+state.MonthlyUsage)
		require.Equal(t, 3.25, state.Base.DailyUsageUSD+state.DailyUsage)
		listed, err = quota.ListByUser(ctx, usage.Command.UserID)
		require.NoError(t, err)
		require.Zero(t, listed[0].MonthlyUsageUSD)
		// Removing and re-adding a quota starts a new allocation, while a duplicate
		// old bill must not attach its image amount to the new quota row.
		require.NoError(t, quota.UpsertForUser(ctx, usage.Command.UserID, nil))
		limit := float64(10)
		require.NoError(t, quota.UpsertForUser(ctx, usage.Command.UserID, []UserPlatformQuotaRecord{{Platform: usage.Platform, MonthlyLimitUSD: &limit}}))
		require.NoError(t, quota.BatchSnapshotUsage(ctx, []UserPlatformQuotaSnapshot{snapshot}, time.Now()))
		_, err = repo.ApplyImageUsage(ctx, usage)
		require.NoError(t, err)
		state, err = repo.LoadImagePlatformQuota(ctx, usage.Command.UserID, usage.Platform, time.Now(), nil)
		require.NoError(t, err)
		require.Zero(t, state.MonthlyUsage)
		require.Zero(t, state.Base.MonthlyUsageUSD, "a previous allocation's snapshot must not populate the replacement")
	})

	t.Run("rollover changes version and drops expired image amounts", func(t *testing.T) {
		usage := fixture(t)
		_, err := repo.ApplyImageUsage(ctx, usage)
		require.NoError(t, err)
		state, err := repo.LoadImagePlatformQuota(ctx, usage.Command.UserID, usage.Platform, time.Now(), nil)
		require.NoError(t, err)
		version := state.Base.WindowVersion
		future := time.Now().Add(31 * 24 * time.Hour)
		state, err = repo.LoadImagePlatformQuota(ctx, usage.Command.UserID, usage.Platform, future, nil)
		require.NoError(t, err)
		require.Greater(t, state.Base.WindowVersion, version)
		require.Zero(t, state.DailyUsage+state.WeeklyUsage+state.MonthlyUsage)
	})

	t.Run("expired quota events prune without reopening a bill", func(t *testing.T) {
		usage := fixture(t)
		_, err := repo.ApplyImageUsage(ctx, usage)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(ctx, "UPDATE image_task_platform_quota_usage SET created_at=now()-interval '31 days' WHERE request_id=$1", usage.Command.RequestID)
		require.NoError(t, err)
		active := fixture(t)
		_, err = repo.ApplyImageUsage(ctx, active)
		require.NoError(t, err)
		require.NoError(t, repo.PruneImageUsage(ctx))
		_, err = repo.ApplyImageUsage(ctx, usage)
		require.NoError(t, err)
		check(t, usage, 98.75, 1.25, 0, 1)
		check(t, active, 98.75, 1.25, 1.25, 1)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		require.ErrorIs(t, repo.PruneImageUsage(canceled), context.Canceled)
	})
}
