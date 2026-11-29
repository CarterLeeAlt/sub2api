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

func TestWHAMRejectsResponseAfterConcurrentReauthorization(t *testing.T) {
	for _, operation := range []string{"snapshot", "snapshot_without_week", "spark_shadow", "threshold_recovery", "quota429_recovery"} {
		for _, tc := range []struct {
			name, key string
			value     any
		}{
			{"same_workspace_new_member", "chatgpt_user_id", "member-b"},
			{"new_workspace", "chatgpt_account_id", "workspace-b"},
			{"new_realm", "chatgpt_account_is_fedramp", true},
			{"token_rotation", "access_token", "token-b"},
			{"agent_key", "agent_private_key", "key-b"},
			{"agent_task", "task_id", "task-b"},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				client := testEntClient(t)
				account := mustCreateAccount(t, client, &service.Account{Name: tc.name, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
					Credentials: map[string]any{"access_token": "token-a", "chatgpt_account_id": "workspace-a", "chatgpt_user_id": "member-a"}})
				accounts, ok := NewAccountRepository(client, integrationDB, nil).(*accountRepository)
				require.True(t, ok)
				targetID := account.ID
				if operation == "spark_shadow" {
					shadow := mustCreateAccount(t, client, &service.Account{Name: "spark-shadow", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, ParentAccountID: &account.ID, QuotaDimension: service.QuotaDimensionSpark})
					targetID = shadow.ID
				}
				generation := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
				limitedAt := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Minute)
				resetAt := limitedAt.Add(time.Hour)
				const stateJSON = `{"version":1,"source":"openai_codex_quota_429","window":"7d"}`
				if operation == "threshold_recovery" {
					_, err := integrationDB.ExecContext(ctx, `UPDATE accounts SET extra=jsonb_build_object('codex_wham_usage_updated_at',$2::text),temp_unschedulable_until=$3,temp_unschedulable_reason='threshold-pause' WHERE id=$1`, targetID, generation, resetAt)
					require.NoError(t, err)
				}
				if operation == "quota429_recovery" {
					_, err := integrationDB.ExecContext(ctx, `UPDATE accounts SET extra=jsonb_build_object('codex_wham_usage_updated_at',$2::text,$3::text,$4::jsonb),rate_limited_at=$5,rate_limit_reset_at=$6 WHERE id=$1`, targetID, generation, service.OpenAICodexRateLimitStateExtraKey, stateJSON, limitedAt, resetAt)
					require.NoError(t, err)
				}
				apply := func(identity *service.Account) (bool, error) {
					switch operation {
					case "threshold_recovery":
						return accounts.ReconcileAccountSchedulingThresholdPauseIfSnapshotUnchanged(ctx, targetID, identity, "threshold-pause", generation, nil, "")
					case "quota429_recovery":
						return accounts.ClearOpenAICodexQuotaRateLimitIfSnapshotUnchanged(ctx, targetID, identity, limitedAt, resetAt, stateJSON, generation)
					default:
						updates := map[string]any{"codex_wham_usage_updated_at": generation, "codex_wham_7d_used_percent": 10, "codex_wham_7d_reset_at": resetAt.Format(time.RFC3339)}
						if operation != "snapshot_without_week" {
							updates["codex_wham_7d_window_present"] = true
						}
						return accounts.UpdateOpenAICodexWhamSnapshotIfNewer(ctx, targetID, identity, generation, updates)
					}
				}
				blocker, err := client.Tx(ctx)
				require.NoError(t, err)
				defer func() { _ = blocker.Rollback() }()
				var blockerPID int
				require.NoError(t, scanSingleRow(ctx, blocker.Client(), "SELECT pg_backend_pid()", nil, &blockerPID))
				credentials := map[string]any{"access_token": "token-a", "chatgpt_account_id": "workspace-a", "chatgpt_user_id": "member-a"}
				credentials[tc.key] = tc.value
				require.NoError(t, accounts.UpdateCredentials(dbent.NewTxContext(ctx, blocker), account.ID, credentials))
				var expectedEvents int
				require.NoError(t, scanSingleRow(ctx, blocker.Client(), "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1", []any{targetID}, &expectedEvents))
				type result struct {
					applied bool
					err     error
				}
				done := make(chan result, 1)
				go func() {
					applied, err := apply(account)
					done <- result{applied, err}
				}()
				require.Eventually(t, func() bool {
					var blocked bool
					err := integrationDB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))", blockerPID).Scan(&blocked)
					return err == nil && blocked
				}, 2*time.Second, 5*time.Millisecond, "WHAM must reach the reauthorization row lock")
				require.NoError(t, blocker.Commit())
				got := <-done
				require.NoError(t, got.err)
				require.False(t, got.applied, "a late member-A query must not populate member-B's quota")
				var actualEvents int
				require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1", targetID).Scan(&actualEvents))
				require.Equal(t, expectedEvents, actualEvents, "rejected identity must not emit a scheduler event")
				target, err := accounts.GetByID(ctx, targetID)
				require.NoError(t, err)
				switch operation {
				case "threshold_recovery":
					require.NotNil(t, target.TempUnschedulableUntil)
					require.Equal(t, "threshold-pause", target.TempUnschedulableReason)
				case "quota429_recovery":
					require.NotNil(t, target.RateLimitedAt)
					require.NotNil(t, target.RateLimitResetAt)
				default:
					require.NotContains(t, target.Extra, "codex_wham_usage_updated_at")
				}
				current, err := accounts.GetByID(ctx, account.ID)
				require.NoError(t, err)
				applied, err := apply(current)
				require.NoError(t, err)
				require.True(t, applied, "a fresh query using the current identity must still apply")
				require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1", targetID).Scan(&actualEvents))
				require.Equal(t, expectedEvents+1, actualEvents, "accepted mutation and event commit together")
			})
		}
	}
}
