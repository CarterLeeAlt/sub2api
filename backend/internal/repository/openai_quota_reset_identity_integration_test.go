//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func quotaResetIdentityFixture(t *testing.T, shadow bool) (*accountRepository, *service.Account, int64) {
	t.Helper()
	client := testEntClient(t)
	repo := NewAccountRepository(client, integrationDB, nil).(*accountRepository)
	a := mustCreateAccount(t, client, &service.Account{Name: "quota-reset-identity", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "token-a", "chatgpt_account_id": "workspace-a", "chatgpt_user_id": "member-a", "_token_version": 1}})
	ids := []int64{a.ID}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for i := len(ids) - 1; i >= 0; i-- {
			_, err := integrationDB.ExecContext(ctx, "DELETE FROM scheduler_outbox WHERE account_id=$1", ids[i])
			require.NoError(t, err)
			_, err = integrationDB.ExecContext(ctx, "DELETE FROM accounts WHERE id=$1", ids[i])
			require.NoError(t, err)
		}
	})
	target := a.ID
	if shadow {
		child := mustCreateAccount(t, client, &service.Account{Name: "quota-reset-shadow", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, ParentAccountID: &a.ID, QuotaDimension: service.QuotaDimensionSpark})
		ids = append(ids, child.ID)
		target = child.ID
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, err := integrationDB.ExecContext(t.Context(), `UPDATE accounts SET status='error',error_message='original-error',schedulable=false,
		rate_limited_at=$2,rate_limit_reset_at=$3,overload_until=$3,temp_unschedulable_until=$3,temp_unschedulable_reason='original-pause',
		extra='{"unrelated":"keep","model_rate_limits":{"model":{"reset_at":"later"}},"codex_reset_credit_snapshot":{"available_count":2}}'::jsonb
		WHERE id=$1`, target, now, now.Add(time.Hour))
	require.NoError(t, err)
	a, err = repo.GetByID(t.Context(), a.ID)
	require.NoError(t, err)
	return repo, a, target
}

func TestOpenAIQuotaResetRejectsConcurrentIdentityChange(t *testing.T) {
	for _, operation := range []string{"recovery", "credits", "spark_credits"} {
		for _, change := range []struct{ name, sql string }{
			{"member", `credentials=jsonb_set(credentials,'{chatgpt_user_id}','"member-b"')`},
			{"workspace", `credentials=jsonb_set(credentials,'{chatgpt_account_id}','"workspace-b"')`},
			{"fedramp", `credentials=jsonb_set(credentials,'{chatgpt_account_is_fedramp}','true')`},
			{"token", `credentials=jsonb_set(credentials,'{access_token}','"token-b"')`},
			{"version", `credentials=jsonb_set(credentials,'{_token_version}','2')`},
			{"agent_task", `credentials=jsonb_set(credentials,'{task_id}','"task-b"')`},
		} {
			t.Run(operation+"/"+change.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				repo, expected, target := quotaResetIdentityFixture(t, operation == "spark_credits")
				before, err := repo.GetByID(ctx, target)
				require.NoError(t, err)
				generation := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
				apply := func(identity *service.Account) (bool, error) {
					if operation == "recovery" {
						return repo.RecoverOpenAIQuotaResetIfUnchanged(ctx, identity)
					}
					return repo.UpdateOpenAIResetCreditSnapshotIfNewer(ctx, target, identity, generation, &service.OpenAIResetCreditSnapshot{AvailableCount: 7, FetchedAt: generation})
				}
				blocker, err := repo.client.Tx(ctx)
				require.NoError(t, err)
				defer func() { _ = blocker.Rollback() }()
				var blockerPID int
				require.NoError(t, scanSingleRow(ctx, blocker.Client(), "SELECT pg_backend_pid()", nil, &blockerPID))
				_, err = blocker.Client().ExecContext(ctx, "UPDATE accounts SET "+change.sql+" WHERE id=$1", expected.ID)
				require.NoError(t, err)
				var eventsBefore int
				require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1", target).Scan(&eventsBefore))
				type result struct {
					applied bool
					err     error
				}
				done := make(chan result, 1)
				go func() { applied, err := apply(expected); done <- result{applied, err} }()
				require.Eventually(t, func() bool {
					var blocked bool
					err := integrationDB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))", blockerPID).Scan(&blocked)
					return err == nil && blocked
				}, 2*time.Second, 5*time.Millisecond, "mutation must wait for the credential change")
				require.NoError(t, blocker.Commit())
				got := <-done
				require.NoError(t, got.err)
				require.False(t, got.applied)
				after, err := repo.GetByID(ctx, target)
				require.NoError(t, err)
				require.Equal(t, before.Status, after.Status)
				require.Equal(t, before.ErrorMessage, after.ErrorMessage)
				require.Equal(t, before.RateLimitedAt, after.RateLimitedAt)
				require.Equal(t, before.RateLimitResetAt, after.RateLimitResetAt)
				require.Equal(t, before.OverloadUntil, after.OverloadUntil)
				require.Equal(t, before.TempUnschedulableUntil, after.TempUnschedulableUntil)
				require.Equal(t, before.TempUnschedulableReason, after.TempUnschedulableReason)
				require.Equal(t, before.Extra, after.Extra)
				var eventsAfter int
				require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1", target).Scan(&eventsAfter))
				require.Equal(t, eventsBefore, eventsAfter)
				current, err := repo.GetByID(ctx, expected.ID)
				require.NoError(t, err)
				applied, err := apply(current)
				require.NoError(t, err)
				require.True(t, applied)
				after, err = repo.GetByID(ctx, target)
				require.NoError(t, err)
				require.False(t, after.Schedulable, "manual scheduling choice must remain")
				require.Equal(t, "keep", after.Extra["unrelated"])
				if operation == "recovery" {
					require.Equal(t, service.StatusActive, after.Status)
					require.Empty(t, after.ErrorMessage)
					require.Nil(t, after.RateLimitedAt)
					require.Nil(t, after.RateLimitResetAt)
					require.Nil(t, after.OverloadUntil)
					require.Nil(t, after.TempUnschedulableUntil)
					require.Empty(t, after.TempUnschedulableReason)
					require.NotContains(t, after.Extra, "model_rate_limits")
					eventsBefore++
				} else {
					require.Equal(t, float64(7), after.Extra["codex_reset_credit_snapshot"].(map[string]any)["available_count"])
				}
				require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1", target).Scan(&eventsAfter))
				require.Equal(t, eventsBefore, eventsAfter, "only accepted runtime recovery emits an event; display caches do not")
			})
		}
	}
}

func TestOpenAIQuotaResetPreservesNewRuntimeState(t *testing.T) {
	for _, change := range []string{
		`status='disabled'`, `error_message='new-error'`, `rate_limited_at=rate_limited_at+interval '1 second'`,
		`rate_limit_reset_at=rate_limit_reset_at+interval '1 second'`, `overload_until=overload_until+interval '1 second'`,
		`temp_unschedulable_until=temp_unschedulable_until+interval '1 second'`, `temp_unschedulable_reason='new-pause'`,
		`extra=jsonb_set(extra,'{model_rate_limits}','{"new":true}')`,
		`extra=extra||'{"openai_codex_rate_limit_state":{"new":true}}'::jsonb`,
		`extra=extra||'{"openai_upstream_health":{"kind":"auth_invalid"}}'::jsonb`,
	} {
		t.Run(change, func(t *testing.T) {
			repo, expected, _ := quotaResetIdentityFixture(t, false)
			_, err := integrationDB.ExecContext(t.Context(), "UPDATE accounts SET "+change+" WHERE id=$1", expected.ID)
			require.NoError(t, err)
			before, err := repo.GetByID(t.Context(), expected.ID)
			require.NoError(t, err)
			applied, err := repo.RecoverOpenAIQuotaResetIfUnchanged(t.Context(), expected)
			require.NoError(t, err)
			require.False(t, applied)
			after, err := repo.GetByID(t.Context(), expected.ID)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestOpenAIQuotaResetTransactionRollback(t *testing.T) {
	repo, expected, _ := quotaResetIdentityFixture(t, false)
	// A failed outbox insert must roll back the state recovery in the same SQL.
	failing := *repo
	failing.sql = &failAtomicSchedulerOutboxSQLExecutor{sqlExecutor: integrationDB}
	applied, err := failing.RecoverOpenAIQuotaResetIfUnchanged(t.Context(), expected)
	require.Error(t, err)
	require.False(t, applied)
	after, err := repo.GetByID(t.Context(), expected.ID)
	require.NoError(t, err)
	require.Equal(t, expected, after)
	// Caller-owned transactions include both cache/recovery and outbox writes.
	tx, err := repo.client.Tx(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	txCtx := dbent.NewTxContext(t.Context(), tx)
	applied, err = repo.RecoverOpenAIQuotaResetIfUnchanged(txCtx, expected)
	require.NoError(t, err)
	require.True(t, applied)
	generation := time.Now().UTC().Format(time.RFC3339Nano)
	applied, err = repo.UpdateOpenAIResetCreditSnapshotIfNewer(txCtx, expected.ID, expected, generation, &service.OpenAIResetCreditSnapshot{AvailableCount: 7, FetchedAt: generation})
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, tx.Rollback())
	after, err = repo.GetByID(t.Context(), expected.ID)
	require.NoError(t, err)
	require.Equal(t, expected, after)
}

func TestOpenAIResetCreditSnapshotCallerTransactions(t *testing.T) {
	for _, mode := range []string{"transaction_client", "transaction_context", "context_with_nil_client"} {
		for _, finish := range []string{"rollback", "commit"} {
			t.Run(mode+"/"+finish, func(t *testing.T) {
				base, expected, _ := quotaResetIdentityFixture(t, false)
				ctx := t.Context()
				tx, err := base.client.Tx(ctx)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				repo := base
				if mode == "transaction_client" {
					repo = newAccountRepositoryWithSQL(tx.Client(), tx, nil)
					require.Nil(t, dbent.TxFromContext(ctx))
				} else {
					ctx = dbent.NewTxContext(ctx, tx)
					if mode == "context_with_nil_client" {
						copy := *base
						copy.client = nil
						repo = &copy
					}
				}
				generation := time.Now().UTC().Format(time.RFC3339Nano)
				apply := func(count int) (bool, error) {
					return repo.UpdateOpenAIResetCreditSnapshotIfNewer(ctx, expected.ID, expected, generation, &service.OpenAIResetCreditSnapshot{AvailableCount: count, FetchedAt: generation})
				}
				applied, err := apply(7)
				require.NoError(t, err)
				require.True(t, applied)
				applied, err = apply(9)
				require.NoError(t, err)
				require.False(t, applied, "same-generation rejection must leave the caller transaction open")
				inside, err := repo.GetByID(ctx, expected.ID)
				require.NoError(t, err)
				require.Equal(t, float64(7), inside.Extra["codex_reset_credit_snapshot"].(map[string]any)["available_count"])
				outside, err := base.GetByID(t.Context(), expected.ID)
				require.NoError(t, err)
				require.Equal(t, expected.Extra, outside.Extra, "the entry point must not commit the caller's update")
				_, err = tx.Client().ExecContext(ctx, `UPDATE accounts SET extra=extra||'{"caller_write":true}'::jsonb WHERE id=$1`, expected.ID)
				require.NoError(t, err, "the caller can safely continue writing after accepted and rejected snapshots")
				if finish == "rollback" {
					require.NoError(t, tx.Rollback())
				} else {
					require.NoError(t, tx.Commit())
				}
				after, err := base.GetByID(t.Context(), expected.ID)
				require.NoError(t, err)
				if finish == "rollback" {
					require.Equal(t, expected.Extra, after.Extra)
				} else {
					require.Equal(t, float64(7), after.Extra["codex_reset_credit_snapshot"].(map[string]any)["available_count"])
					require.Equal(t, true, after.Extra["caller_write"])
				}
			})
		}
	}
	t.Run("nil_client_without_transaction", func(t *testing.T) {
		_, expected, _ := quotaResetIdentityFixture(t, false)
		generation := time.Now().UTC().Format(time.RFC3339Nano)
		applied, err := (&accountRepository{}).UpdateOpenAIResetCreditSnapshotIfNewer(t.Context(), expected.ID, expected, generation, &service.OpenAIResetCreditSnapshot{AvailableCount: 7, FetchedAt: generation})
		require.ErrorContains(t, err, "account repository client is unavailable")
		require.False(t, applied)
	})
}
