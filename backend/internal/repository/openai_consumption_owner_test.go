//go:build unit

package repository

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func applyLegacyConsumptionForTest(t *testing.T, db *sql.DB, through time.Time) error {
	t.Helper()
	_, err := RecoverLegacyOpenAIConsumption(t.Context(), db, OpenAIConsumptionLegacyRecovery{AccountID: 3, Through: through, Apply: true, AllLegacyOwnersStopped: true, Evidence: "isolated fixture owners stopped"})
	return err
}

func TestOpenAIConsumptionOwnerActiveLockAndRecovery(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	other := &usageLogRepository{sql: db}
	first, err := repo.AcquireOpenAIConsumptionOwner(t.Context())
	require.NoError(t, err)
	t.Cleanup(first.Release)
	second, err := other.AcquireOpenAIConsumptionOwner(t.Context())
	require.NoError(t, err)
	t.Cleanup(second.Release)
	require.NotEqual(t, first.ID, second.ID)
	at := time.Now().Add(-40 * 24 * time.Hour)
	require.NoError(t, repo.BeginOwnedOpenAIConsumption(t.Context(), "long", 3, "member", "all", at, first.ID))
	require.NoError(t, other.BeginOwnedOpenAIConsumption(t.Context(), "other", 3, "member", "all", at, second.ID))
	// An old request, or even an expired lease, does not override a held lock.
	_, err = db.Exec(`UPDATE openai_consumption_owners SET lease_until=now()-interval '1 second' WHERE id=$1`, first.ID)
	require.NoError(t, err)
	require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
	var pending int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_invocations WHERE status='pending'`).Scan(&pending))
	require.Equal(t, 2, pending)
	first.Release()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- recoverOpenAIConsumption(t.Context(), db) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	var status string
	var finished time.Time
	require.NoError(t, db.QueryRow(`SELECT status,finished_at FROM openai_consumption_invocations WHERE id='long'`).Scan(&status, &finished))
	require.Equal(t, "unmetered", status)
	require.WithinDuration(t, time.Now(), finished, 5*time.Second)
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id='other'`).Scan(&status))
	require.Equal(t, "pending", status)
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Requests)
	require.Equal(t, int64(1), stats.IncompleteRequests)
	require.Zero(t, stats.CostUSD)
}

func TestOpenAIConsumptionOwnerSharedLifetimeRenews(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	first, err := repo.AcquireOpenAIConsumptionOwner(t.Context())
	require.NoError(t, err)
	t.Cleanup(first.Release)
	second, err := repo.AcquireOpenAIConsumptionOwner(t.Context())
	require.NoError(t, err)
	t.Cleanup(second.Release)
	require.Equal(t, first.ID, second.ID)
	first.Release()
	require.NoError(t, second.Context.Err(), "one completed call cannot cancel another stream")
	var before time.Time
	require.NoError(t, db.QueryRow(`SELECT lease_until FROM openai_consumption_owners WHERE id=$1`, second.ID).Scan(&before))
	require.Eventually(t, func() bool {
		var renewed bool
		err := db.QueryRow(`SELECT lease_until>$2 FROM openai_consumption_owners WHERE id=$1`, second.ID, before).Scan(&renewed)
		return err == nil && renewed
	}, 8*time.Second, 50*time.Millisecond)
	require.NoError(t, second.Context.Err())
	second.Release()
	require.Error(t, second.Context.Err())
}

func TestOpenAIConsumptionOwnerLostSessionCancelsExecution(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	owner, err := repo.AcquireOpenAIConsumptionOwner(t.Context())
	require.NoError(t, err)
	t.Cleanup(owner.Release)
	require.NoError(t, repo.BeginOwnedOpenAIConsumption(t.Context(), "lost", 3, "member", "all", time.Now(), owner.ID))
	var pid int
	require.NoError(t, repo.consumptionOwners.current.conn.QueryRowContext(t.Context(), `SELECT pg_backend_pid()`).Scan(&pid))
	_, err = db.Exec(`SELECT pg_terminate_backend($1)`, pid)
	require.NoError(t, err)
	select {
	case <-owner.Context.Done():
	case <-time.After(9 * time.Second):
		t.Fatal("owner loss did not cancel execution")
	}
	// The execution cancellation precedes the recovery fence.
	require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
	var status string
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id='lost'`).Scan(&status))
	require.Equal(t, "pending", status)
	owner.Release()
	_, err = db.Exec(`UPDATE openai_consumption_owners SET lease_until=now()-interval '1 second' WHERE id=$1`, owner.ID)
	require.NoError(t, err)
	require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id='lost'`).Scan(&status))
	require.Equal(t, "unmetered", status)
}

func TestOpenAIConsumptionOwnerRetriesFrozenTerminal(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	owner, err := repo.AcquireOpenAIConsumptionOwner(t.Context())
	require.NoError(t, err)
	t.Cleanup(owner.Release)
	entry := consumptionCommand("retry").OpenAIConsumption
	entry.InvocationID = "retry"
	entry.PricingAt, entry.CompletedAt = time.Now().Add(-3*time.Minute), time.Now().Add(-2*time.Minute)
	entry.Status = "incomplete"
	require.NoError(t, repo.BeginOwnedOpenAIConsumption(t.Context(), entry.InvocationID, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt, owner.ID))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, repo.FinishOpenAIConsumption(cancelled, entry.InvocationID, entry.Pool, "awaiting", entry.CompletedAt, entry))
	entry.CostUSD = 999
	entry.Parts[0].Price.Model = "mutated-after-freeze"
	require.Error(t, repo.FinishOpenAIConsumption(cancelled, entry.InvocationID, "all", "ignored", time.Now(), nil))
	// A different active call may keep this owner alive indefinitely. Its failed
	// terminal must still be flushed independently of the owner's retirement.
	require.NoError(t, repo.consumptionOwners.current.flushTerminals())
	for range 2 {
		require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
	}
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Requests)
	require.Equal(t, int64(1), stats.IncompleteRequests)
	require.InDelta(t, .2, stats.CostUSD, 1e-9)
	var status string
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id='retry'`).Scan(&status))
	require.Equal(t, "settled", status)
}

func TestOpenAIConsumptionOwnerFinishedWithoutUsageRecoversWhileOwnerLives(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	owner, err := repo.AcquireOpenAIConsumptionOwner(t.Context())
	require.NoError(t, err)
	t.Cleanup(owner.Release)
	started := time.Now().Add(-time.Minute)
	require.NoError(t, repo.BeginOwnedOpenAIConsumption(t.Context(), "no-usage", 3, "member", "all", started, owner.ID))
	require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), "no-usage", "main", "awaiting", time.Now(), nil))
	require.NoError(t, repo.BeginOwnedOpenAIConsumption(t.Context(), "still-active", 3, "member", "all", started, owner.ID))
	for range 2 {
		require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
	}
	var status string
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id='no-usage'`).Scan(&status))
	require.Equal(t, "unmetered", status)
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id='still-active'`).Scan(&status))
	require.Equal(t, "pending", status)
	require.NoError(t, owner.Context.Err())
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.IncompleteRequests)
}

func TestOpenAIConsumptionOwnerSettlementWaitKeepsLivenessSession(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	owner, err := repo.AcquireOpenAIConsumptionOwner(t.Context())
	require.NoError(t, err)
	t.Cleanup(owner.Release)
	require.NoError(t, repo.BeginOwnedOpenAIConsumption(t.Context(), "blocked-terminal", 3, "member", "all", time.Now(), owner.ID))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, repo.FinishOpenAIConsumption(cancelled, "blocked-terminal", "all", "unmetered", time.Now(), nil))
	blocker, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	require.NoError(t, lockOpenAIConsumptionMember(t.Context(), blocker, "member"))
	active := repo.consumptionOwners.current
	require.Error(t, active.flushTerminals(), "a contended settlement has a bounded flush budget")
	require.NoError(t, active.conn.PingContext(t.Context()), "settlement timeout must not close the owner lock connection")
	require.NoError(t, owner.Context.Err(), "other active streams keep their owner")
	require.NoError(t, blocker.Rollback())
	require.NoError(t, active.flushTerminals())
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.IncompleteRequests)
}

func TestOpenAIConsumptionLegacyCutoffAndNewBaseline(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	member := service.OpenAIConsumptionIdentity(account)
	cutoff := time.Now().Add(-time.Minute)
	require.Error(t, applyLegacyConsumptionForTest(t, db, time.Time{}))
	require.Error(t, applyLegacyConsumptionForTest(t, db, time.Now().Add(time.Hour)))
	for i := range 101 {
		require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), fmt.Sprintf("legacy-%d", i), 3, member, "all", cutoff.Add(-time.Minute)))
	}
	require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), "after-cutoff", 3, member, "all", cutoff.Add(time.Second)))
	// Automatic recovery cannot infer ownership of pre-upgrade calls.
	require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_invocations WHERE status='pending'`).Scan(&count))
	require.Equal(t, 102, count)
	for range 2 {
		require.NoError(t, applyLegacyConsumptionForTest(t, db, cutoff))
	}
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_invocations WHERE status='pending'`).Scan(&count))
	require.Equal(t, 1, count)
	// The still-running post-cutoff call must finish via its real lifecycle.
	require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), "after-cutoff", "all", "unmetered", time.Now(), nil))
	at := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
	reset := at.Add(5 * 24 * time.Hour)
	for i, cost := range []float64{4, 6} {
		cmd := consumptionCommand(fmt.Sprintf("new-%d", i))
		cmd.OpenAIConsumption.MemberIdentity = member
		cmd.OpenAIConsumption.PricingAt = at.Add(time.Duration(i)*time.Minute + 10*time.Second)
		cmd.OpenAIConsumption.CompletedAt = cmd.OpenAIConsumption.PricingAt.Add(time.Second)
		cmd.OpenAIConsumption.CostUSD, cmd.OpenAIConsumption.Parts[0].CostUSD = cost, cost
		_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
		require.NoError(t, err)
	}
	for i, percent := range []float64{40, 48, 60} {
		insertQuotaTestObservation(t, db, account, at.Add(time.Duration(i)*time.Minute), reset, 604800, percent)
	}
	got, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", at.Add(2*time.Minute+time.Second))
	require.NoError(t, err)
	require.Equal(t, "ready", got["7d"].Status)
	require.InDelta(t, 50, *got["7d"].TotalUSD, 1e-9)
	require.Equal(t, int64(102), got["7d"].IncompleteRequests)
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(102), stats.IncompleteRequests)
	require.InDelta(t, 10, stats.CostUSD, 1e-9)
	// A reset starts another comparable segment; closed unknown calls cannot
	// follow it forever as pending, while lifetime missing counts remain intact.
	nextAt := at.Add(7 * 24 * time.Hour)
	nextReset := reset.Add(7 * 24 * time.Hour)
	for i, cost := range []float64{2, 3} {
		cmd := consumptionCommand(fmt.Sprintf("reset-%d", i))
		cmd.OpenAIConsumption.MemberIdentity = member
		cmd.OpenAIConsumption.PricingAt = nextAt.Add(time.Duration(i)*time.Minute + 10*time.Second)
		cmd.OpenAIConsumption.CompletedAt = cmd.OpenAIConsumption.PricingAt.Add(time.Second)
		cmd.OpenAIConsumption.CostUSD, cmd.OpenAIConsumption.Parts[0].CostUSD = cost, cost
		_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
		require.NoError(t, err)
	}
	for i, percent := range []float64{10, 14, 20} {
		insertQuotaTestObservation(t, db, account, nextAt.Add(time.Duration(i)*time.Minute), nextReset, 604800, percent)
	}
	got, err = repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", nextAt.Add(2*time.Minute+time.Second))
	require.NoError(t, err)
	require.Equal(t, "ready", got["7d"].Status)
	require.False(t, got["7d"].Historical)
	require.InDelta(t, 50, *got["7d"].TotalUSD, 1e-9)
	stats, err = repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(102), stats.IncompleteRequests)
}

func TestOpenAIConsumptionRecoveredGapLateIncomplete(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	cmd := consumptionCommand("mixed-image")
	entry := cmd.OpenAIConsumption
	entry.InvocationID = "mixed-image"
	entry.PricingAt, entry.CompletedAt = time.Now().Add(-3*time.Minute), time.Now().Add(-2*time.Minute)
	entry.Status, entry.CostUSD = "incomplete", .04565
	entry.Parts[0].CostUSD = .04565
	entry.Parts = append(entry.Parts, service.OpenAIConsumptionPart{Model: "gpt-image-2.5-sunburst", Source: "image_gen", Status: "tool_usage_incomplete", Usage: service.OpenAIUsage{InputTokens: 289, OutputTokens: 515, ImageOutputTokens: 515}})
	require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), entry.InvocationID, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt))
	require.NoError(t, applyLegacyConsumptionForTest(t, db, time.Now().Add(-time.Minute)))
	for range 2 {
		_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
		require.NoError(t, err)
	}
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Requests)
	require.Equal(t, int64(1), stats.IncompleteRequests)
	require.InDelta(t, .04565, stats.CostUSD, 1e-9)
	var status, tool string
	require.NoError(t, db.QueryRow(`SELECT status,detail->'parts'->1->>'status' FROM openai_consumption WHERE invocation_id='mixed-image'`).Scan(&status, &tool))
	require.Equal(t, "incomplete", status)
	require.Equal(t, "tool_usage_incomplete", tool)
}

func TestOpenAIConsumptionRecoveredGapLateFreezeAndBilling(t *testing.T) {
	for _, incomplete := range []bool{false, true} {
		for _, order := range []string{"freeze_then_record", "freeze_then_recover", "record_then_freeze", "concurrent"} {
			t.Run(fmt.Sprintf("incomplete_%t/%s", incomplete, order), func(t *testing.T) {
				db := consumptionTestDB(t)
				repo := &usageLogRepository{sql: db}
				owner, err := repo.AcquireOpenAIConsumptionOwner(t.Context())
				require.NoError(t, err)
				t.Cleanup(owner.Release)
				cmd := consumptionCommand("late-writer")
				entry := cmd.OpenAIConsumption
				entry.InvocationID = "late-writer"
				entry.CompletedAt = time.Now().Add(-26 * time.Hour)
				entry.PricingAt = entry.CompletedAt.Add(-time.Minute)
				wantIncomplete := int64(0)
				if incomplete {
					wantIncomplete = 1
					entry.Status, entry.CostUSD, entry.Parts[0].CostUSD = "incomplete", .04565, .04565
					entry.Parts = append(entry.Parts, service.OpenAIConsumptionPart{Source: "image_gen", Model: "gpt-image-2.5-sunburst", Status: "tool_usage_incomplete", Usage: service.OpenAIUsage{InputTokens: 289, OutputTokens: 515, ImageOutputTokens: 515}})
				}
				require.NoError(t, repo.BeginOwnedOpenAIConsumption(t.Context(), entry.InvocationID, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt, owner.ID))
				// The execution fence expires while a writer/callback still owns
				// its reference. Final usage is already received, but not frozen.
				active := repo.consumptionOwners.current
				active.cancel()
				<-active.done
				require.Equal(t, 1, active.refs)
				_, err = db.Exec(`UPDATE openai_consumption_owners SET lease_until=now()-interval '1 second' WHERE id=$1`, owner.ID)
				require.NoError(t, err)
				require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
				before, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
				require.NoError(t, err)
				require.Equal(t, int64(1), before.Requests)
				require.Equal(t, int64(1), before.IncompleteRequests)
				freeze := func() error {
					return repo.FinishOpenAIConsumption(t.Context(), entry.InvocationID, entry.Pool, "awaiting", entry.CompletedAt, entry)
				}
				record := func() error { _, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd); return err }
				switch order {
				case "freeze_then_record":
					for range 2 {
						require.NoError(t, freeze())
					}
					require.NoError(t, record())
				case "freeze_then_recover":
					for range 2 {
						require.NoError(t, freeze())
					}
					require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
					var balance float64
					require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
					require.Equal(t, 100.0, balance, "statistical recovery never debits the customer")
					stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
					require.NoError(t, err)
					require.Equal(t, int64(1), stats.Requests)
					require.Equal(t, wantIncomplete, stats.IncompleteRequests)
					require.InDelta(t, entry.CostUSD, stats.CostUSD, 1e-9)
				case "record_then_freeze":
					require.NoError(t, record())
					require.NoError(t, freeze())
				case "concurrent":
					var wg sync.WaitGroup
					errs := make(chan error, 3)
					for _, action := range []func() error{freeze, record, func() error { return recoverOpenAIConsumption(t.Context(), db) }} {
						wg.Add(1)
						go func() { defer wg.Done(); errs <- action() }()
					}
					wg.Wait()
					close(errs)
					for err := range errs {
						require.NoError(t, err)
					}
				}
				for range 2 {
					require.NoError(t, record())
					require.NoError(t, freeze())
					require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
				}
				stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
				require.NoError(t, err)
				require.Equal(t, int64(1), stats.Requests)
				require.Equal(t, wantIncomplete, stats.IncompleteRequests)
				require.InDelta(t, entry.CostUSD, stats.CostUSD, 1e-9)
				var status, tool string
				var balance float64
				var rows, claims, debits int
				require.NoError(t, db.QueryRow(`SELECT (SELECT status FROM openai_consumption_invocations WHERE id='late-writer'),(SELECT count(*) FROM openai_consumption),(SELECT count(*) FROM openai_consumption_claims),(SELECT count(*) FROM usage_billing_dedup),(SELECT balance FROM users WHERE id=1)`).Scan(&status, &rows, &claims, &debits, &balance))
				require.Equal(t, "settled", status)
				require.Equal(t, 1, rows)
				require.Equal(t, 1, claims)
				require.Equal(t, 1, debits)
				require.Equal(t, 98.0, balance)
				if incomplete {
					require.NoError(t, db.QueryRow(`SELECT detail->'parts'->1->>'status' FROM openai_consumption`).Scan(&tool))
					require.Equal(t, "tool_usage_incomplete", tool)
				}
			})
		}
	}
}

func TestOpenAIConsumptionOwnerPruningKeepsLocksAndReferences(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	owner, err := repo.AcquireOpenAIConsumptionOwner(t.Context())
	require.NoError(t, err)
	t.Cleanup(owner.Release)
	_, err = db.Exec(`UPDATE openai_consumption_owners SET lease_until=now()-interval '1 second' WHERE id=$1`, owner.ID)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO openai_consumption_owners(id,lease_until) VALUES('needed',now()-interval '1 second');
	 INSERT INTO openai_consumption_invocations(id,account_id,member_identity,pool,started_at,status,owner_id) VALUES('needs-owner',3,'member','all',now(),'pending','needed');
	 INSERT INTO openai_consumption_owners(id,lease_until) SELECT 'prunable-'||n,now()-interval '1 day' FROM generate_series(1,1001)n`)
	require.NoError(t, err)
	for _, want := range []int64{1000, 1, 0} {
		count, err := pruneOpenAIConsumptionOwnerBatch(t.Context(), db)
		require.NoError(t, err)
		require.Equal(t, want, count)
	}
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_owners`).Scan(&count))
	require.Equal(t, 2, count)
	owner.Release()
	removed, err := pruneOpenAIConsumptionOwnerBatch(t.Context(), db)
	require.NoError(t, err)
	require.Equal(t, int64(1), removed)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_owners WHERE id='needed'`).Scan(&count))
	require.Equal(t, 1, count)
}
