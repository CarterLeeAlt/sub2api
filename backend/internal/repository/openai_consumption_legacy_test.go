//go:build unit

package repository

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIConsumptionLegacyPreviewApplyAndRollback(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	cutoff := time.Now().Add(-time.Minute)
	for _, id := range []string{"legacy", "after", "owned", "frozen", "other-account"} {
		at, account := cutoff.Add(-time.Minute), int64(3)
		if id == "after" {
			at = cutoff.Add(time.Second)
		}
		if id == "other-account" {
			account = 4
		}
		require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), id, account, "member", "all", at))
	}
	_, err := db.Exec(`UPDATE openai_consumption_invocations SET owner_id='live-owner' WHERE id='owned'`)
	require.NoError(t, err)
	entry := consumptionCommand("frozen").OpenAIConsumption
	entry.InvocationID = "frozen"
	entry.PricingAt, entry.CompletedAt = cutoff.Add(-time.Minute), cutoff.Add(-time.Second)
	require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), "frozen", entry.Pool, "awaiting", entry.CompletedAt, entry))
	options := OpenAIConsumptionLegacyRecovery{AccountID: 3, Through: cutoff}
	preview, err := RecoverLegacyOpenAIConsumption(t.Context(), db, options)
	require.NoError(t, err)
	require.False(t, preview.Applied)
	require.Zero(t, preview.Changed)
	require.Len(t, preview.Rows, 4)
	actions := map[string]string{}
	for _, row := range preview.Rows {
		actions[row.InvocationID] = row.Action
		require.Equal(t, int64(3), row.AccountID)
	}
	require.Equal(t, map[string]string{"legacy": "close_unknown", "after": "retain_after_cutoff", "owned": "retain_owned", "frozen": "retain_frozen_usage"}, actions)
	var status string
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id='legacy'`).Scan(&status))
	require.Equal(t, "pending", status)
	options.Apply = true
	_, err = RecoverLegacyOpenAIConsumption(t.Context(), db, options)
	require.Error(t, err)
	options.AllLegacyOwnersStopped, options.Evidence = true, "isolated fixture verified shutdown"
	_, err = db.Exec(`CREATE FUNCTION reject_legacy_gap() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test unavailable'; END $$;
	 CREATE TRIGGER reject_legacy_gap BEFORE INSERT ON openai_consumption_daily FOR EACH ROW EXECUTE FUNCTION reject_legacy_gap()`)
	require.NoError(t, err)
	_, err = RecoverLegacyOpenAIConsumption(t.Context(), db, options)
	require.ErrorContains(t, err, "test unavailable")
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id='legacy'`).Scan(&status))
	require.Equal(t, "pending", status)
	_, err = db.Exec(`DROP TRIGGER reject_legacy_gap ON openai_consumption_daily; DROP FUNCTION reject_legacy_gap()`)
	require.NoError(t, err)
	applied, err := RecoverLegacyOpenAIConsumption(t.Context(), db, options)
	require.NoError(t, err)
	require.True(t, applied.Applied)
	require.Equal(t, 1, applied.Changed)
	replay, err := RecoverLegacyOpenAIConsumption(t.Context(), db, options)
	require.NoError(t, err)
	require.Zero(t, replay.Changed)
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id='other-account'`).Scan(&status))
	require.Equal(t, "pending", status)
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Requests)
	require.Equal(t, int64(1), stats.IncompleteRequests)
}
