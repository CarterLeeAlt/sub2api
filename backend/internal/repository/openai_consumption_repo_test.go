//go:build unit

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func consumptionTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("SCOPED_ADMIN_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated SCOPED_ADMIN_TEST_DSN")
	}
	base, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("consumption_test_%d", time.Now().UnixNano())
	_, err = base.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn+" search_path="+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
		_, err := base.Exec("DROP SCHEMA " + schema + " CASCADE")
		require.NoError(t, err)
		require.NoError(t, base.Close())
	})
	_, err = db.Exec(`CREATE TABLE users(id bigint PRIMARY KEY,balance numeric(20,8),updated_at timestamptz,deleted_at timestamptz);
		INSERT INTO users(id,balance) VALUES(1,100);
		CREATE TABLE usage_billing_dedup(id bigserial PRIMARY KEY,request_id text,api_key_id bigint,request_fingerprint text,UNIQUE(request_id,api_key_id));
		CREATE TABLE usage_billing_dedup_archive(LIKE usage_billing_dedup);`)
	require.NoError(t, err)
	columns := strings.Split(strings.TrimPrefix(usageLogSelectColumns, "id, "), ", ")
	for i := range columns {
		columns[i] += " " + usageLogInsertArgTypes[i]
	}
	_, err = db.Exec("CREATE TABLE usage_logs(id bigserial PRIMARY KEY," + strings.Join(columns, ", ") + ",UNIQUE(request_id,api_key_id))")
	require.NoError(t, err)
	ddl, err := migrations.FS.ReadFile("264_openai_consumption.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = db.Exec(string(ddl))
		require.NoError(t, err)
	}
	quotaDDL, err := migrations.FS.ReadFile("265_openai_quota_observations.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = db.Exec(string(quotaDDL))
		require.NoError(t, err)
	}
	ownerDDL, err := migrations.FS.ReadFile("266_openai_consumption_owners.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = db.Exec(string(ownerDDL))
		require.NoError(t, err)
	}
	return db
}

func consumptionCommand(id string) *service.UsageBillingCommand {
	at := time.Now().UTC()
	return &service.UsageBillingCommand{RequestID: id, APIKeyID: 2, AccountID: 3, UserID: 1, BalanceCost: 2,
		OpenAIConsumption: &service.OpenAIConsumption{MemberIdentity: "member", Pool: "main", CompletedAt: at, PricingAt: at, Status: "complete", CostUSD: 0.2,
			Parts: []service.OpenAIConsumptionPart{{Model: "model", Source: "model", PriceVersion: "version", Status: "complete", CostUSD: 0.2, Usage: service.OpenAIUsage{InputTokens: 100}, Price: &service.PlatformModelPrice{Model: "model", Source: "openai_official", Version: "version"}}}}}
}

func TestOpenAIConsumptionAtomicReplayAndRetention(t *testing.T) {
	db := consumptionTestDB(t)
	repo := NewUsageBillingRepository(nil, db)
	command := consumptionCommand("request")
	command.Normalize()
	var wg sync.WaitGroup
	errors := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); copy := *command; _, err := repo.Apply(t.Context(), &copy); errors <- err }()
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	check := func(wantDetails int) {
		var balance, cost float64
		var requests, details int
		require.NoError(t, db.QueryRow(`SELECT (SELECT balance FROM users WHERE id=1),SUM(cost_usd),SUM(requests),(SELECT count(*) FROM openai_consumption) FROM openai_consumption_daily`).Scan(&balance, &cost, &requests, &details))
		require.Equal(t, 98.0, balance)
		require.InDelta(t, 0.2, cost, 1e-10)
		require.Equal(t, 1, requests)
		require.Equal(t, wantDetails, details)
	}
	check(1)
	_, err := db.Exec(`INSERT INTO usage_logs(request_id) VALUES('request'); DELETE FROM usage_logs;`)
	require.NoError(t, err)
	check(1)
	// A new repository instance replays the serialized frozen event after restart.
	encoded, err := json.Marshal(command)
	require.NoError(t, err)
	var recovered service.UsageBillingCommand
	require.NoError(t, json.Unmarshal(encoded, &recovered))
	result, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), &recovered)
	require.NoError(t, err)
	require.False(t, result.Applied)
	// 90-day boundary: a fresh late-arriving event is not pruned.
	_, err = db.Exec(`UPDATE openai_consumption SET completed_at=now()-interval '91 days'`)
	require.NoError(t, err)
	require.NoError(t, pruneOpenAIConsumption(t.Context(), db))
	check(1)
	_, err = db.Exec(`UPDATE openai_consumption SET recorded_at=now()-interval '91 days'`)
	require.NoError(t, err)
	require.NoError(t, pruneOpenAIConsumption(t.Context(), db))
	check(0)
	result, err = repo.Apply(t.Context(), &recovered)
	require.NoError(t, err)
	require.False(t, result.Applied)
	check(0)
	var prices int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_prices`).Scan(&prices))
	require.Equal(t, 1, prices)
}

func TestOpenAIConsumptionImageRecoveryTransaction(t *testing.T) {
	db := consumptionTestDB(t)
	command := consumptionCommand("image_task:recovery")
	usage := &service.ImageTaskUsage{Command: command, Log: &service.UsageLog{RequestID: command.RequestID, UserID: command.UserID, APIKeyID: command.APIKeyID, AccountID: command.AccountID, Model: "model", ActualCost: 2, TotalCost: 2, CreatedAt: time.Now()}, Cost: &service.CostBreakdown{ActualCost: 2, TotalCost: 2}}
	_, err := db.Exec(`CREATE FUNCTION reject_receipt() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'receipt offline'; END $$;
		CREATE TRIGGER reject_receipt BEFORE INSERT ON usage_logs FOR EACH ROW EXECUTE FUNCTION reject_receipt()`)
	require.NoError(t, err)
	repo := NewDurableImageUsageRepository(db)
	_, err = repo.ApplyImageUsage(t.Context(), usage)
	require.ErrorContains(t, err, "receipt offline")
	var count int
	var balance float64
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption`).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
	require.Equal(t, 100.0, balance)
	_, err = db.Exec(`DROP TRIGGER reject_receipt ON usage_logs; DROP FUNCTION reject_receipt()`)
	require.NoError(t, err)
	body, err := json.Marshal(usage)
	require.NoError(t, err)
	var recovered service.ImageTaskUsage
	require.NoError(t, json.Unmarshal(body, &recovered))
	for range 3 {
		_, err = NewDurableImageUsageRepository(db).ApplyImageUsage(t.Context(), &recovered)
		require.NoError(t, err)
	}
	stats, err := (&usageLogRepository{sql: db}).GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Requests)
	require.InDelta(t, 0.2, stats.CostUSD, 1e-10)
	require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
	require.Equal(t, 98.0, balance)
}

func TestOpenAIConsumptionRollbackAndBatch(t *testing.T) {
	db := consumptionTestDB(t)
	repo := NewUsageBillingRepository(nil, db)
	command := consumptionCommand("rollback")
	command.UserID = 999
	_, err := repo.Apply(t.Context(), command)
	require.ErrorIs(t, err, service.ErrUserNotFound)
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption`).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM usage_billing_dedup`).Scan(&count))
	require.Zero(t, count)
	command = consumptionCommand("batch-1")
	second := consumptionCommand("batch-2")
	second.OpenAIConsumption.Status = "incomplete"
	results, err := repo.ApplyBatch(t.Context(), []*service.UsageBillingCommand{command, second})
	require.NoError(t, err)
	for _, result := range results {
		require.NoError(t, result.Err)
		require.True(t, result.Result.Applied)
	}
	results, err = repo.ApplyBatch(t.Context(), []*service.UsageBillingCommand{command, second})
	require.NoError(t, err)
	for _, result := range results {
		require.NoError(t, result.Err)
		require.False(t, result.Result.Applied)
	}
	stats, err := (&usageLogRepository{sql: db}).GetOpenAIConsumptionStats(context.Background(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(2), stats.Requests)
	require.Equal(t, int64(1), stats.IncompleteRequests)
	require.InDelta(t, 0.4, stats.CostUSD, 1e-10)
	other := *command
	other.RequestFingerprint = ""
	copy := *command.OpenAIConsumption
	copy.MemberIdentity = "other"
	other.OpenAIConsumption = &copy
	_, err = repo.Apply(t.Context(), &other)
	require.ErrorIs(t, err, service.ErrUsageBillingRequestConflict)
}

func TestOpenAIQuotaObservationsAnchorJitterBeforeCountingConsumption(t *testing.T) {
	for _, window := range []string{"5h", "7d"} {
		t.Run(window, func(t *testing.T) {
			db := consumptionTestDB(t)
			account := &service.Account{ID: 56, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			member := service.OpenAIConsumptionIdentity(account)
			start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
			seconds := 18000
			if window == "7d" {
				seconds = 604800
			}
			reset := start.Add(time.Duration(seconds) * time.Second)
			prefix := "codex_wham_" + window + "_"
			periodID := window + ":" + start.Format(time.RFC3339Nano)
			repo := &usageLogRepository{sql: db}
			for i, jitter := range []time.Duration{0, time.Second, -time.Second, time.Second, 5 * time.Second} {
				cmd := consumptionCommand(fmt.Sprintf("jitter-%s-%d", window, i))
				cmd.BalanceCost = 0
				cmd.OpenAIConsumption.MemberIdentity = member
				cmd.OpenAIConsumption.CompletedAt = start.Add(time.Duration(i)*2*time.Minute + 718*time.Millisecond)
				cmd.OpenAIConsumption.PricingAt = cmd.OpenAIConsumption.CompletedAt.Add(-100 * time.Millisecond)
				cmd.OpenAIConsumption.CostUSD, cmd.OpenAIConsumption.Parts[0].CostUSD = 2.01, 2.01
				_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
				require.NoError(t, err)
				at := start.Add(time.Duration(i*2+1) * time.Minute)
				updates := map[string]any{
					"codex_wham_query_started_at": at.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano),
					"codex_wham_pool": "main", "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
					prefix + "window_present": true, prefix + "reset_at": reset.Add(jitter).Format(time.RFC3339Nano),
					prefix + "reported_reset_at": int(reset.Add(jitter).Unix()), prefix + "window_seconds": seconds, prefix + "used_percent": float64(3 * (i + 1)),
					prefix + "period_id": periodID,
				}
				tx, err := db.BeginTx(t.Context(), nil)
				require.NoError(t, err)
				t.Cleanup(func() { _ = tx.Rollback() })
				require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, updates))
				require.NoError(t, tx.Commit())
				var persistedStart, persistedReset time.Time
				var encoded []byte
				var count int
				var cost float64
				require.NoError(t, db.QueryRow(`SELECT period_start,reset_at,requests,cost_usd,reading FROM openai_quota_observations
				 WHERE member_identity=$1 AND window_kind=$2 ORDER BY query_ended DESC LIMIT 1`, member, window).Scan(&persistedStart, &persistedReset, &count, &cost, &encoded))
				expectedStart := start
				if i >= 2 {
					expectedStart = start.Add(-time.Second)
				}
				require.True(t, expectedStart.Equal(persistedStart))
				require.True(t, reset.Equal(persistedReset))
				require.Equal(t, i+1, count)
				require.InDelta(t, 2.01*float64(i+1), cost, 1e-9, "首单完成于周期起点后718毫秒，抖动不能把它移出累计")
				var reading service.OpenAIQuotaObservation
				require.NoError(t, json.Unmarshal(encoded, &reading))
				require.True(t, reading.PeriodStart.Equal(persistedStart))
				require.True(t, reading.ResetAt.Equal(persistedReset))
				require.Equal(t, "/"+periodID, reading.ResetMarker)
				before, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", at.Add(time.Second))
				require.NoError(t, err)
				require.Equal(t, i+1, before[window].Samples)
				if i == 0 {
					require.Equal(t, "collecting", before[window].Status)
					require.Equal(t, "insufficient_samples", before[window].Reason)
					require.Nil(t, before[window].TotalUSD)
				} else {
					require.Equal(t, "ready", before[window].Status)
					require.InDelta(t, 67, *before[window].TotalUSD, 1e-9)
				}
				_, err = db.Exec(`INSERT INTO usage_logs(request_id) VALUES('jitter-receipt'); DELETE FROM usage_logs`)
				require.NoError(t, err)
				after, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", at.Add(time.Second))
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
			// A real reset can keep its scheduled end. Its first 0% observation
			// must count only from the new boundary, independent of the old anchor.
			at := start.Add(10 * time.Minute)
			updates := map[string]any{
				"codex_wham_query_started_at": at.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano),
				"codex_wham_pool": "main", "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
				prefix + "window_present": true, prefix + "reset_at": reset.Format(time.RFC3339Nano),
				prefix + "reported_reset_at": int(reset.Unix()), prefix + "window_seconds": seconds, prefix + "used_percent": 0,
				prefix + "period_id":    window + ":reset:" + at.Format(time.RFC3339Nano),
				prefix + "period_start": at.Format(time.RFC3339Nano), prefix + "period_end": reset.Format(time.RFC3339Nano),
			}
			tx, err := db.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, updates))
			require.NoError(t, tx.Commit())
			readings, err := repo.getOpenAIQuotaObservations(t.Context(), member, "main", at.Add(time.Second))
			require.NoError(t, err)
			require.Len(t, readings[window], 1)
			require.True(t, at.Equal(readings[window][0].PeriodStart))
			require.Zero(t, readings[window][0].CostUSD)
			got, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", at.Add(time.Second))
			require.NoError(t, err)
			require.Equal(t, "collecting", got[window].Status)
			require.Nil(t, got[window].TotalUSD)
		})
	}
}

func TestOpenAIQuotaObservationsLegacyJitter(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	// 模拟已有库中未锚定的历史观测；最后一条的边界比前两条多一秒。
	_, err := f.db.Exec(`UPDATE openai_quota_observations SET period_start=period_start+interval '1 second',reset_at=reset_at+interval '1 second',
	 reading=jsonb_set(jsonb_set(reading,'{period_start}',to_jsonb(period_start+interval '1 second')),'{reset_at}',to_jsonb(reset_at+interval '1 second'))
	 WHERE window_kind='7d' AND query_started=$1`, f.at.Add(2*time.Hour))
	require.NoError(t, err)
	got, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", f.at.Add(2*time.Hour+time.Second))
	require.NoError(t, err)
	require.Equal(t, 3, got["7d"].Samples)
	require.Equal(t, "ready", got["7d"].Status)
	require.InDelta(t, 50, *got["7d"].TotalUSD, 1e-9)
}
