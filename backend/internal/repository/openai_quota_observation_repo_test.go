//go:build unit

package repository

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestOpenAIQuotaObservationsLateSettlementAndPools(t *testing.T) {
	db := consumptionTestDB(t)
	usage := &usageLogRepository{sql: db}
	start := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
	end := start.Add(5 * 24 * time.Hour)
	account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	member := service.OpenAIConsumptionIdentity(account)
	observe := func(at time.Time, percent float64, pool string) {
		updates := map[string]any{"codex_wham_query_started_at": at.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano), "codex_wham_pool": pool, "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
			"codex_wham_7d_window_present": true, "codex_wham_7d_reset_at": end.Format(time.RFC3339Nano), "codex_wham_7d_reported_reset_at": int(end.Unix()), "codex_wham_7d_window_seconds": 604800, "codex_wham_7d_used_percent": percent}
		tx, err := db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, updates))
		require.NoError(t, tx.Commit())
	}
	observe(start, 40, "main")
	write := func(id string, cost float64, from, to time.Time, pool string, late bool) *service.UsageBillingCommand {
		// Registration can precede admission across a query boundary. The frozen
		// upstream price time must clear that provisional overlap after completion.
		require.NoError(t, usage.BeginOpenAIConsumption(t.Context(), id, 3, member, pool, from.Add(-3*time.Minute)))
		cmd := consumptionCommand(id)
		cmd.OpenAIConsumption.MemberIdentity = member
		cmd.OpenAIConsumption.Pool = pool
		cmd.OpenAIConsumption.PricingAt = from
		cmd.OpenAIConsumption.CompletedAt = to
		cmd.OpenAIConsumption.InvocationID = id
		cmd.OpenAIConsumption.CostUSD = cost
		cmd.OpenAIConsumption.Parts[0].CostUSD = cost
		require.NoError(t, usage.FinishOpenAIConsumption(t.Context(), id, pool, "awaiting", to, cmd.OpenAIConsumption))
		if !late {
			_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
			require.NoError(t, err)
		}
		return cmd
	}
	write("first", 4, start.Add(time.Minute), start.Add(2*time.Minute), "main", false)
	observe(start.Add(time.Hour), 48, "main")
	late := write("late", 6, start.Add(65*time.Minute), start.Add(66*time.Minute), "main", true)
	observe(start.Add(2*time.Hour), 60, "main")
	estimates, err := usage.GetOpenAIQuotaEstimates(t.Context(), member, "main", start.Add(2*time.Hour+time.Second))
	require.NoError(t, err)
	require.Equal(t, "ready", estimates["7d"].Status)
	require.InDelta(t, 50, *estimates["7d"].TotalUSD, 1e-10)
	require.Equal(t, "pending_usage", estimates["7d"].Reason)
	for range 2 {
		_, err = NewUsageBillingRepository(nil, db).Apply(t.Context(), late)
		require.NoError(t, err)
	}
	estimates, err = usage.GetOpenAIQuotaEstimates(t.Context(), member, "main", start.Add(2*time.Hour+time.Second))
	require.NoError(t, err)
	require.NotNil(t, estimates["7d"].TotalUSD)
	require.InDelta(t, 50, *estimates["7d"].TotalUSD, 1e-10)
	require.Equal(t, 10.0, estimates["7d"].WindowCostUSD)
	// Spark settlement cannot change a main-pool cumulative cutoff.
	write("spark", 200, start.Add(time.Minute), start.Add(2*time.Minute), "spark", false)
	_, err = db.Exec(`DELETE FROM usage_logs`)
	require.NoError(t, err)
	afterRestart, err := (&usageLogRepository{sql: db}).GetOpenAIQuotaEstimates(t.Context(), member, "main", start.Add(2*time.Hour+time.Second))
	require.NoError(t, err)
	require.Equal(t, estimates, afterRestart)
	// 已结算的跨边界请求保留金额区间，配对仍可更新容量。
	write("crossing", 2, start.Add(119*time.Minute), start.Add(121*time.Minute), "main", false)
	afterCross, err := usage.GetOpenAIQuotaEstimates(t.Context(), member, "main", start.Add(2*time.Hour+time.Second))
	require.NoError(t, err)
	require.Equal(t, "boundary_overlap", afterCross["7d"].Reason)
	require.InDelta(t, 50, *afterCross["7d"].TotalUSD, 1e-10)
	require.InDelta(t, (4.0/7+8.0/11)*50, *afterCross["7d"].UpperUSD, 1e-10)
}

func TestOpenAIConsumptionStatisticalCorrection(t *testing.T) {
	db := consumptionTestDB(t)
	ddl, err := migrations.FS.ReadFile("262_image_task_completions.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(ddl))
	require.NoError(t, err)
	cmd := consumptionCommand("historical")
	cmd.OpenAIConsumption.Endpoint = "/v1/responses"
	cmd.OpenAIConsumption.PricingAt = cmd.OpenAIConsumption.CompletedAt.Add(-time.Minute)
	unit := 10.0
	cmd.OpenAIConsumption.Parts[0].Price.Rates = []service.PlatformPriceRate{{Tier: "standard", Context: "all", Modality: "text", Input: &unit}}
	cmd.OpenAIConsumption.Parts[0].ServiceTier = "standard"
	_, err = db.Exec(`INSERT INTO usage_logs(request_id,api_key_id,account_id,created_at,actual_cost,total_cost) VALUES('historical',2,3,$1,12,15),('unverifiable',2,3,$1,13,16)`, cmd.OpenAIConsumption.CompletedAt)
	require.NoError(t, err)
	encoded, err := json.Marshal(&service.ImageTaskUsage{Command: cmd})
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO image_task_completions(task_id,task,usage,expires_at) VALUES('historical','{}',$1,now()+interval '1 day')`, string(encoded))
	require.NoError(t, err)
	options := OpenAIConsumptionCorrection{AccountID: 3, From: cmd.OpenAIConsumption.CompletedAt.Add(-time.Hour), Through: cmd.OpenAIConsumption.CompletedAt.Add(time.Hour)}
	preview, err := CorrectOpenAIConsumption(t.Context(), db, options)
	require.NoError(t, err)
	require.False(t, preview.Applied)
	require.Equal(t, int64(1), preview.UnverifiableLogs)
	require.Equal(t, "eligible", preview.Rows[0].Status)
	require.InDelta(t, .001, preview.Rows[0].CostUSD, 1e-10)
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption`).Scan(&count))
	require.Zero(t, count)
	options.Apply = true
	for range 2 {
		_, err = CorrectOpenAIConsumption(t.Context(), db, options)
		require.NoError(t, err)
	}
	var balance, actual, total, cost float64
	require.NoError(t, db.QueryRow(`SELECT (SELECT balance FROM users WHERE id=1),(SELECT SUM(actual_cost) FROM usage_logs),(SELECT SUM(total_cost) FROM usage_logs),(SELECT SUM(cost_usd) FROM openai_consumption_daily)`).Scan(&balance, &actual, &total, &cost))
	require.Equal(t, 100.0, balance)
	require.Equal(t, 25.0, actual)
	require.Equal(t, 31.0, total)
	require.InDelta(t, .001, cost, 1e-10)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption`).Scan(&count))
	require.Equal(t, 1, count)
}

func TestOpenAIConsumptionRecoversFrozenMeterWithoutDebit(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	cmd := consumptionCommand("customer-request")
	entry := cmd.OpenAIConsumption
	entry.InvocationID = "upstream-invocation"
	entry.PricingAt = time.Now().Add(-3 * time.Minute)
	entry.CompletedAt = time.Now().Add(-2 * time.Minute)
	require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), entry.InvocationID, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt))
	require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), entry.InvocationID, entry.Pool, "awaiting", entry.CompletedAt, entry))
	for range 2 {
		require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
	}
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Requests)
	require.InDelta(t, .2, stats.CostUSD, 1e-10)
	var balance float64
	require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
	require.Equal(t, 100.0, balance)
	// The delayed customer settlement has another request key; the invocation
	// identity still prevents recording its official consumption a second time.
	for range 2 {
		_, err = NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
		require.NoError(t, err)
	}
	stats, err = repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Requests)
	require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
	require.Equal(t, 98.0, balance)
}

func insertQuotaTestObservation(t *testing.T, db *sql.DB, account *service.Account, at, reset time.Time, seconds int, used float64) {
	t.Helper()
	insertQuotaTestUpdates(t, db, account, weeklyQuotaTestPoll(at, reset, seconds, used))
}

func weeklyQuotaTestPoll(at, reset time.Time, seconds int, used float64) map[string]any {
	return map[string]any{
		"codex_wham_query_started_at": at.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano),
		"codex_wham_pool": "main", "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
		"codex_wham_7d_window_present": true, "codex_wham_7d_reset_at": reset.Format(time.RFC3339Nano), "codex_wham_7d_reported_reset_at": int(reset.Unix()),
		"codex_wham_7d_window_seconds": seconds, "codex_wham_7d_used_percent": used,
	}
}

func insertQuotaTestUpdates(t *testing.T, db *sql.DB, account *service.Account, updates map[string]any) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, updates))
	require.NoError(t, tx.Commit())
}

func insertStoredQuotaTestReading(t *testing.T, db *sql.DB, reading service.OpenAIQuotaObservation) {
	t.Helper()
	data, err := json.Marshal(reading)
	require.NoError(t, err)
	mix, err := json.Marshal(reading.Workloads)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO openai_quota_observations
	 (member_identity,pool,window_kind,generation,query_started,query_ended,period_start,reset_at,reading,cost_usd,requests,workloads)
	 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, reading.MemberIdentity, reading.Pool, reading.Window,
		reading.QueryEnded.Format(time.RFC3339Nano), reading.QueryStarted, reading.QueryEnded, reading.PeriodStart, reading.ResetAt,
		string(data), reading.CostUSD, reading.Requests, string(mix))
	require.NoError(t, err)
}

func loadWeeklyQuotaTestReading(t *testing.T, db *sql.DB, member string, ended time.Time) service.OpenAIQuotaObservation {
	t.Helper()
	var data []byte
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT reading FROM openai_quota_observations
	 WHERE member_identity=$1 AND pool='main' AND window_kind='7d' AND generation=$2`, member, ended.Format(time.RFC3339Nano)).Scan(&data))
	var reading service.OpenAIQuotaObservation
	require.NoError(t, json.Unmarshal(data, &reading))
	return reading
}

func TestOpenAIQuotaObservationsLongRunningAndExpiredPending(t *testing.T) {
	for _, tc := range []struct {
		name, status, pool, reason string
		start, finish              time.Duration
	}{
		{"早于查询范围仍在途", "pending", "main", "pending_usage", -40 * 24 * time.Hour, 0},
		{"早于周期已完成待结算", "awaiting", "main", "", -4 * 24 * time.Hour, -3 * 24 * time.Hour},
		{"跨入周期待结算", "awaiting", "main", "pending_usage", -4 * 24 * time.Hour, -24 * time.Hour},
		{"早于查询范围启动但跨过当前采样", "settled", "main", "boundary_overlap", -40 * 24 * time.Hour, 121 * time.Minute},
		{"未确定额度池", "pending", "all", "pending_usage", -40 * 24 * time.Hour, 0},
		{"Spark隔离", "pending", "spark", "", -40 * 24 * time.Hour, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := consumptionTestDB(t)
			repo := &usageLogRepository{sql: db}
			at := time.Now().UTC().Truncate(time.Second).Add(-3 * time.Hour)
			reset := at.Add(5 * 24 * time.Hour)
			account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			member := service.OpenAIConsumptionIdentity(account)
			for i, cost := range []float64{4, 6} {
				cmd := consumptionCommand(fmt.Sprintf("priced-%d", i))
				cmd.OpenAIConsumption.MemberIdentity = member
				cmd.OpenAIConsumption.PricingAt = at.Add(time.Duration(i)*time.Hour + time.Minute)
				cmd.OpenAIConsumption.CompletedAt = cmd.OpenAIConsumption.PricingAt.Add(time.Minute)
				cmd.OpenAIConsumption.CostUSD, cmd.OpenAIConsumption.Parts[0].CostUSD = cost, cost
				_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
				require.NoError(t, err)
			}
			for i, percent := range []float64{40, 48, 60} {
				insertQuotaTestObservation(t, db, account, at.Add(time.Duration(i)*time.Hour), reset, 604800, percent)
			}
			require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), "cross-period", 3, member, tc.pool, at.Add(tc.start)))
			if tc.status != "pending" {
				require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), "cross-period", tc.pool, tc.status, at.Add(tc.finish), nil))
			}
			got, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", at.Add(2*time.Hour+time.Second))
			require.NoError(t, err)
			require.Equal(t, tc.reason, got["7d"].Reason)
			if tc.reason == "" {
				require.NotNil(t, got["7d"].TotalUSD)
				require.InDelta(t, 50, *got["7d"].TotalUSD, 1e-10)
			} else {
				require.Nil(t, got["7d"].TotalUSD, "所有样本均有待结算或未知边界时，没有真实配对可供回退")
			}
		})
	}
}

func TestOpenAIQuotaObservationsActualWindowAndMissingUsage(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	member := service.OpenAIConsumptionIdentity(account)
	// 观测保留边界附近的实际窗口长于七天，缺失调用须按实际周期起点读取。
	observationAt := at.Add(-29 * 24 * time.Hour)
	insertQuotaTestObservation(t, db, account, observationAt, observationAt.Add(24*time.Hour), 14*86400, 40)
	require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), "old-unmetered", 3, member, "main", at.Add(-40*24*time.Hour)))
	require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), "old-unmetered", "main", "unmetered", at.Add(-39*24*time.Hour), nil))
	got, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", at)
	require.NoError(t, err)
	require.Equal(t, int64(1), got["7d"].IncompleteRequests)
	require.Equal(t, "window_expired", got["7d"].Reason)
	require.Nil(t, got["7d"].TotalUSD)
}

func TestOpenAIQuotaObservationsConflictingGeneration(t *testing.T) {
	db := consumptionTestDB(t)
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	reset := at.Add(5 * 24 * time.Hour)
	account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	member := service.OpenAIConsumptionIdentity(account)
	for range 2 {
		insertQuotaTestObservation(t, db, account, at, reset, 604800, 40)
	}
	var verified bool
	var count int
	require.NoError(t, db.QueryRow(`SELECT (reading->>'verified')::boolean FROM openai_quota_observations WHERE member_identity=$1 AND window_kind='7d'`, member).Scan(&verified))
	require.True(t, verified, "内容相同的重复观测保持有效")
	other := *account
	other.ID = 4
	updates := map[string]any{
		"codex_wham_query_started_at": at.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano),
		"codex_wham_pool": "main", "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
		"codex_wham_7d_window_present": true, "codex_wham_7d_reset_at": reset.Format(time.RFC3339Nano), "codex_wham_7d_reported_reset_at": int(reset.Unix()),
		"codex_wham_7d_window_seconds": 604800, "codex_wham_7d_used_percent": 40.0,
		service.OpenAIWeeklyPeriodStartKey: at.Add(-time.Hour).Format(time.RFC3339Nano),
	}
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, &other, updates))
	require.NoError(t, tx.Commit())
	// 原账号再重试也不能把冲突证据覆盖成可靠观测。
	insertQuotaTestObservation(t, db, account, at, reset, 604800, 40)
	require.NoError(t, db.QueryRow(`SELECT count(*),bool_and((reading->>'verified')::boolean) FROM openai_quota_observations WHERE member_identity=$1 AND window_kind='7d'`, member).Scan(&count, &verified))
	require.Equal(t, 1, count)
	require.False(t, verified)
	got, err := (&usageLogRepository{sql: db}).GetOpenAIQuotaEstimates(t.Context(), member, "main", at.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, "unverified_observation", got["7d"].Reason)
	require.Nil(t, got["7d"].TotalUSD)
}

func TestOpenAIConsumptionFrozenPricesAtomicAndCompact(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	cmd := consumptionCommand("compact")
	entry := cmd.OpenAIConsumption
	entry.InvocationID = "compact"
	entry.PricingAt = time.Now().Add(-3 * time.Minute)
	entry.CompletedAt = time.Now().Add(-2 * time.Minute)
	require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), entry.InvocationID, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt))
	for range 2 {
		require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), entry.InvocationID, entry.Pool, "awaiting", entry.CompletedAt, entry))
	}
	require.NotNil(t, entry.Parts[0].Price, "冻结不能修改正常结算命令的价卡")
	var encoded []byte
	require.NoError(t, db.QueryRow(`SELECT consumption FROM openai_consumption_invocations WHERE id='compact'`).Scan(&encoded))
	var frozen service.OpenAIConsumption
	require.NoError(t, json.Unmarshal(encoded, &frozen))
	require.Nil(t, frozen.Parts[0].Price)
	require.Equal(t, entry.Parts[0].PriceVersion, frozen.Parts[0].PriceVersion)
	require.Equal(t, entry.CostUSD, frozen.CostUSD)
	var prices int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_prices`).Scan(&prices))
	require.Equal(t, 1, prices)
	require.NoError(t, recoverOpenAIConsumption(t.Context(), db), "纳秒完成时间应按数据库精度核对")

	failed := consumptionCommand("atomic")
	failed.OpenAIConsumption.InvocationID = "atomic"
	failed.OpenAIConsumption.Parts[0].PriceVersion = "another-version"
	failed.OpenAIConsumption.Parts[0].Price.Version = "another-version"
	require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), "atomic", 3, entry.MemberIdentity, entry.Pool, failed.OpenAIConsumption.PricingAt))
	_, err := db.Exec(`CREATE FUNCTION reject_price() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'price offline'; END $$;
	 CREATE TRIGGER reject_price BEFORE INSERT ON openai_consumption_prices FOR EACH ROW EXECUTE FUNCTION reject_price()`)
	require.NoError(t, err)
	err = repo.FinishOpenAIConsumption(t.Context(), "atomic", entry.Pool, "awaiting", failed.OpenAIConsumption.CompletedAt, failed.OpenAIConsumption)
	require.ErrorContains(t, err, "price offline")
	var status string
	var empty bool
	require.NoError(t, db.QueryRow(`SELECT status,consumption IS NULL FROM openai_consumption_invocations WHERE id='atomic'`).Scan(&status, &empty))
	require.Equal(t, "pending", status)
	require.True(t, empty)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_prices`).Scan(&prices))
	require.Equal(t, 1, prices)
	_, err = db.Exec(`DROP TRIGGER reject_price ON openai_consumption_prices; DROP FUNCTION reject_price()`)
	require.NoError(t, err)
	require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), "atomic", entry.Pool, "awaiting", failed.OpenAIConsumption.CompletedAt, failed.OpenAIConsumption))
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_prices`).Scan(&prices))
	require.Equal(t, 2, prices)
}

func TestOpenAIConsumptionRecoveryRequestClaimCollision(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	for _, invocation := range []string{"first-call", "second-call"} {
		cmd := consumptionCommand("same-customer-request")
		entry := cmd.OpenAIConsumption
		entry.InvocationID = invocation
		entry.PricingAt = time.Now().Add(-3 * time.Minute)
		entry.CompletedAt = time.Now().Add(-2 * time.Minute)
		require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), invocation, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt))
		require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), invocation, entry.Pool, "awaiting", entry.CompletedAt, entry))
		tx, err := db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		require.NoError(t, recordOpenAIConsumption(t.Context(), tx, cmd))
		require.NoError(t, tx.Commit())
	}
	var awaiting int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_invocations WHERE status='awaiting'`).Scan(&awaiting))
	require.Equal(t, 1, awaiting, "不同调用复用请求键时，第二个 claim 冲突且保留 awaiting")
	for range 2 {
		require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
	}
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(2), stats.Requests, "两个实际调用分别入账，恢复不能把新调用误当旧调用已结算")
	require.InDelta(t, .4, stats.CostUSD, 1e-10)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_invocations WHERE status='awaiting'`).Scan(&awaiting))
	require.Zero(t, awaiting)
	var balance float64
	require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
	require.Equal(t, 100.0, balance)
}

func TestOpenAIConsumptionRecoveryExistingClaimAndConcurrentBilling(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	cmd := consumptionCommand("concurrent-customer")
	cmd.Normalize()
	entry := cmd.OpenAIConsumption
	entry.InvocationID = "concurrent-upstream"
	entry.PricingAt = time.Now().Add(-3 * time.Minute)
	entry.CompletedAt = time.Now().Add(-2 * time.Minute)
	// 修改冻结内容后重新计算正常账单指纹。
	cmd.RequestFingerprint = ""
	cmd.Normalize()
	require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), entry.InvocationID, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt))
	require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), entry.InvocationID, entry.Pool, "awaiting", entry.CompletedAt, entry))
	errors := make(chan error, 3)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); errors <- recoverOpenAIConsumption(t.Context(), db) }()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
		errors <- err
	}()
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	// 原子正常路径不会产生该状态；显式夹具核对已有认领的孤儿能收敛。
	_, err := db.Exec(`UPDATE openai_consumption_invocations SET status='awaiting' WHERE id=$1`, entry.InvocationID)
	require.NoError(t, err)
	require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Requests)
	require.InDelta(t, .2, stats.CostUSD, 1e-10)
	var balance float64
	var status string
	require.NoError(t, db.QueryRow(`SELECT balance FROM users WHERE id=1`).Scan(&balance))
	require.NoError(t, db.QueryRow(`SELECT status FROM openai_consumption_invocations WHERE id=$1`, entry.InvocationID).Scan(&status))
	require.Equal(t, 98.0, balance)
	require.Equal(t, "settled", status)
}

func TestOpenAIConsumptionRecoveryBatchBound(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	for i := range 101 {
		cmd := consumptionCommand(fmt.Sprintf("bounded-%03d", i))
		entry := cmd.OpenAIConsumption
		entry.InvocationID = cmd.RequestID
		entry.PricingAt = time.Now().Add(-3 * time.Minute)
		entry.CompletedAt = time.Now().Add(-2 * time.Minute)
		require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), entry.InvocationID, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt))
		require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), entry.InvocationID, entry.Pool, "awaiting", entry.CompletedAt, entry))
	}
	for _, want := range []int{1, 0} {
		require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
		var awaiting int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_consumption_invocations WHERE status='awaiting'`).Scan(&awaiting))
		require.Equal(t, want, awaiting)
	}
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(101), stats.Requests)
	require.InDelta(t, 20.2, stats.CostUSD, 1e-8)
}

func TestOpenAIConsumptionFrozenUnpricedAndIdentityMismatch(t *testing.T) {
	t.Run("缺价仍保留缺口", func(t *testing.T) {
		db := consumptionTestDB(t)
		repo := &usageLogRepository{sql: db}
		cmd := consumptionCommand("unpriced")
		entry := cmd.OpenAIConsumption
		entry.InvocationID, entry.Status, entry.CostUSD = "unpriced", "incomplete", 0
		entry.PricingAt, entry.CompletedAt = time.Now().Add(-3*time.Minute), time.Now().Add(-2*time.Minute)
		entry.Parts[0].Status, entry.Parts[0].PriceVersion, entry.Parts[0].CostUSD = "unpriced", "", 0
		entry.Parts[0].Price = &service.PlatformModelPrice{Model: "model", Source: "unpriced"}
		require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), entry.InvocationID, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt))
		require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), entry.InvocationID, entry.Pool, "awaiting", entry.CompletedAt, entry))
		require.NoError(t, recoverOpenAIConsumption(t.Context(), db))
		stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
		require.NoError(t, err)
		require.Equal(t, int64(1), stats.Requests)
		require.Equal(t, int64(1), stats.IncompleteRequests)
		require.Zero(t, stats.CostUSD)
	})
	t.Run("冻结身份错配拒绝恢复", func(t *testing.T) {
		db := consumptionTestDB(t)
		repo := &usageLogRepository{sql: db}
		entry := consumptionCommand("mismatch").OpenAIConsumption
		entry.InvocationID = "different-invocation"
		entry.PricingAt, entry.CompletedAt = time.Now().Add(-3*time.Minute), time.Now().Add(-2*time.Minute)
		require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), "mismatch", 3, entry.MemberIdentity, entry.Pool, entry.PricingAt))
		require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), "mismatch", entry.Pool, "awaiting", entry.CompletedAt, entry))
		require.ErrorContains(t, recoverOpenAIConsumption(t.Context(), db), "冻结消耗与调用身份或完成时间不一致")
		stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
		require.NoError(t, err)
		require.Zero(t, stats.Requests)
	})
}

func TestOpenAIQuotaObservationsDuplicateAccountsNoFalseConflict(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	accountA := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	accountB := &service.Account{ID: 4, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	member := service.OpenAIConsumptionIdentity(accountA)

	start := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	reset := start.Add(7 * 24 * time.Hour)
	prevEnd := start.Add(-time.Minute)
	oldA := map[string]any{
		"codex_wham_query_started_at": prevEnd.Add(-2 * time.Minute).Format(time.RFC3339Nano),
		"codex_wham_usage_updated_at": prevEnd.Add(-time.Minute).Format(time.RFC3339Nano),
		"codex_wham_pool":             "main", "codex_wham_plan_type": "business",
		"codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
		"codex_wham_7d_window_present": true, "codex_wham_7d_reset_at": prevEnd.Format(time.RFC3339Nano),
		"codex_wham_7d_reported_reset_at": int(prevEnd.Unix()), "codex_wham_7d_window_seconds": 604800,
		"codex_wham_7d_used_percent": 90.0,
	}
	require.NotNil(t, service.ApplyOpenAIWeeklyReset(nil, oldA))

	var oldB map[string]any
	for i, used := range []float64{10, 14} {
		at := start.Add(time.Duration(i+1) * 10 * time.Minute)
		if i == 1 {
			cmd := consumptionCommand("dup-member-call")
			cmd.BalanceCost = 0
			cmd.OpenAIConsumption.MemberIdentity = member
			cmd.OpenAIConsumption.CompletedAt = at.Add(-time.Minute)
			cmd.OpenAIConsumption.PricingAt = cmd.OpenAIConsumption.CompletedAt.Add(-time.Second)
			cmd.OpenAIConsumption.CostUSD, cmd.OpenAIConsumption.Parts[0].CostUSD = 2.0, 2.0
			_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
			require.NoError(t, err)
		}
		makePoll := func(jitter time.Duration) map[string]any {
			return map[string]any{
				"codex_wham_query_started_at": at.Format(time.RFC3339Nano),
				"codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano),
				"codex_wham_pool":             "main", "codex_wham_plan_type": "business",
				"codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
				"codex_wham_7d_window_present": true, "codex_wham_7d_reset_at": reset.Add(jitter).Format(time.RFC3339Nano),
				"codex_wham_7d_reported_reset_at": int(reset.Add(jitter).Unix()), "codex_wham_7d_window_seconds": 604800,
				"codex_wham_7d_used_percent": used,
			}
		}
		pollA := makePoll(time.Second)
		pollB := makePoll(0)
		service.ApplyOpenAIWeeklyReset(oldA, pollA)
		service.ApplyOpenAIWeeklyReset(oldB, pollB)
		oldA, oldB = pollA, pollB

		for _, item := range []struct {
			acct *service.Account
			upd  map[string]any
		}{{accountA, pollA}, {accountB, pollB}} {
			tx, err := db.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, item.acct, item.upd))
			require.NoError(t, tx.Commit())
		}
	}

	var count int
	var allVerified bool
	require.NoError(t, db.QueryRow(`SELECT count(*), bool_and((reading->>'verified')::boolean) FROM openai_quota_observations WHERE member_identity=$1 AND window_kind='7d'`, member).Scan(&count, &allVerified))
	require.Equal(t, 2, count)
	require.True(t, allVerified, "duplicate accounts observing the same cycle must not mark shared generation unverified")
	got, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", start.Add(25*time.Minute))
	require.NoError(t, err)
	require.Equal(t, "ready", got["7d"].Status)
	require.InDelta(t, 50.0, *got["7d"].TotalUSD, 1e-9)
	// Replaying an identical generation whose period_start has sub-microsecond nanoseconds must stay verified.
	nanoStart := start.Add(123456789 * time.Nanosecond)
	nanoAt := start.Add(30 * time.Minute).Add(987654321 * time.Nanosecond)
	nanoUpdates := map[string]any{
		"codex_wham_query_started_at": nanoAt.Format(time.RFC3339Nano),
		"codex_wham_usage_updated_at": nanoAt.Add(time.Second).Format(time.RFC3339Nano),
		"codex_wham_pool":             "main", "codex_wham_plan_type": "business",
		"codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
		"codex_wham_7d_window_present": true, "codex_wham_7d_reset_at": reset.Format(time.RFC3339Nano),
		"codex_wham_7d_reported_reset_at": int(reset.Unix()), "codex_wham_7d_window_seconds": 604800,
		"codex_wham_7d_used_percent":       14.0,
		service.OpenAIWeeklyPeriodStartKey: nanoStart.Format(time.RFC3339Nano),
		service.OpenAIWeeklyPeriodEndKey:   reset.Format(time.RFC3339Nano),
		service.OpenAIWeeklyPeriodIDKey:    "7d:reset:" + nanoStart.Format(time.RFC3339Nano),
	}
	for range 2 {
		tx, err := db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, accountA, nanoUpdates))
		require.NoError(t, tx.Commit())
	}
	var nanoVerified bool
	require.NoError(t, db.QueryRow(`SELECT (reading->>'verified')::boolean FROM openai_quota_observations WHERE member_identity=$1 AND window_kind='7d' AND generation=$2`,
		member, nanoAt.Add(time.Second).UTC().Format(time.RFC3339Nano)).Scan(&nanoVerified))
	require.True(t, nanoVerified, "sub-microsecond period_start roundtrip must not cause false generation conflict")
}

func TestOpenAIQuotaObservationsIdleSlidingStaysFresh(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	member := service.OpenAIConsumptionIdentity(account)

	t0 := time.Now().UTC().Truncate(time.Second).Add(-6 * time.Hour)
	makeIdle := func(at time.Time) map[string]any {
		reset := at.Add(5 * time.Hour)
		return map[string]any{
			"codex_wham_query_started_at": at.Format(time.RFC3339Nano),
			"codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano),
			"codex_wham_pool":             "main", "codex_wham_plan_type": "business",
			"codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
			"codex_wham_5h_window_present": true, "codex_wham_5h_reset_at": reset.Format(time.RFC3339Nano),
			"codex_wham_5h_reported_reset_at": int(reset.Unix()), "codex_wham_5h_window_seconds": 18000,
			"codex_wham_5h_used_percent": 0.0,
		}
	}
	poll0 := makeIdle(t0)
	service.ApplyOpenAIWeeklyReset(nil, poll0)
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, poll0))
	require.NoError(t, tx.Commit())

	t5m := t0.Add(5 * time.Minute)
	poll5m := makeIdle(t5m)
	service.ApplyOpenAIWeeklyReset(poll0, poll5m)
	tx, err = db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, poll5m))
	require.NoError(t, tx.Commit())

	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_quota_observations WHERE member_identity=$1 AND window_kind='5h'`, member).Scan(&count))
	require.Equal(t, 1, count, "idle sliding within 10 minutes should skip duplicate row")

	t6 := t0.Add(6 * time.Hour)
	poll6 := makeIdle(t6)
	service.ApplyOpenAIWeeklyReset(poll5m, poll6)
	tx, err = db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, poll6))
	require.NoError(t, tx.Commit())

	require.NoError(t, db.QueryRow(`SELECT count(*) FROM openai_quota_observations WHERE member_identity=$1 AND window_kind='5h'`, member).Scan(&count))
	require.Equal(t, 2, count, "idle sliding past 10 minutes should insert a fresh row without mutating prior generation")

	// Late conflicting submission for G0 must still collide with G0 and mark it unverified.
	conflict0 := makeIdle(t0)
	conflict0["codex_wham_5h_used_percent"] = 12.0
	service.ApplyOpenAIWeeklyReset(nil, conflict0)
	tx, err = db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, conflict0))
	require.NoError(t, tx.Commit())
	var g0Verified bool
	require.NoError(t, db.QueryRow(`SELECT (reading->>'verified')::boolean FROM openai_quota_observations WHERE member_identity=$1 AND window_kind='5h' AND generation=$2`,
		member, t0.Add(time.Second).UTC().Format(time.RFC3339Nano)).Scan(&g0Verified))
	require.False(t, g0Verified, "original idle generation must remain in table to catch late conflicts")

	got, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", t6.Add(5*time.Minute))
	require.NoError(t, err)
	require.Equal(t, "collecting", got["5h"].Status)
	require.Equal(t, "insufficient_samples", got["5h"].Reason)
	require.Nil(t, got["5h"].TotalUSD)
}

func TestOpenAIQuotaObservationsScheduleDriftAndLegacyIsolatedRow(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	member := service.OpenAIConsumptionIdentity(account)
	windows := []struct {
		name, startKey, endKey, idKey string
		duration                      time.Duration
	}{
		{"5h", service.OpenAIFiveHourPeriodStartKey, service.OpenAIFiveHourPeriodEndKey, service.OpenAIFiveHourPeriodIDKey, 5 * time.Hour},
		{"7d", service.OpenAIWeeklyPeriodStartKey, service.OpenAIWeeklyPeriodEndKey, service.OpenAIWeeklyPeriodIDKey, 7 * 24 * time.Hour},
	}
	for _, pool := range []string{"main", "spark"} {
		t.Run(pool, func(t *testing.T) {
			start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
			var previous map[string]any
			insert := func(updates map[string]any) {
				t.Helper()
				tx, err := db.BeginTx(t.Context(), nil)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, updates))
				require.NoError(t, tx.Commit())
			}
			observe := func(at, ended, nominalStart time.Time, percent float64) map[string]any {
				t.Helper()
				updates := map[string]any{
					"codex_wham_query_started_at": at.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": ended.Format(time.RFC3339Nano),
					"codex_wham_pool": pool, "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
					"codex_wham_member_identity": member,
				}
				for _, window := range windows {
					prefix := "codex_wham_" + window.name + "_"
					reset := nominalStart.Add(window.duration)
					updates[prefix+"window_present"] = true
					updates[prefix+"window_seconds"] = int(window.duration.Seconds())
					updates[prefix+"reset_at"] = reset.Format(time.RFC3339Nano)
					updates[prefix+"reported_reset_at"] = int(reset.Unix())
					updates[prefix+"used_percent"] = percent
				}
				service.ApplyOpenAIWeeklyReset(previous, updates)
				insert(updates)
				previous = updates
				return updates
			}
			settle := func(id string, at time.Time, cost float64) {
				t.Helper()
				cmd := consumptionCommand(pool + "-" + id)
				cmd.BalanceCost = 0
				entry := cmd.OpenAIConsumption
				entry.MemberIdentity, entry.Pool = member, pool
				entry.PricingAt, entry.CompletedAt = at.Add(-time.Second), at
				entry.CostUSD, entry.Parts[0].CostUSD = cost, cost
				_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
				require.NoError(t, err)
			}
			assertEstimates := func(now time.Time, status string, cost float64, requests int64) {
				t.Helper()
				got, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, pool, now)
				require.NoError(t, err)
				for _, window := range windows {
					estimate := got[window.name]
					require.NotNil(t, estimate, window.name)
					require.Equal(t, status, estimate.Status, window.name)
					if status == "ready" {
						require.NotNil(t, estimate.TotalUSD, window.name)
						require.InDelta(t, 50, *estimate.TotalUSD, 1e-9, window.name)
					} else {
						require.Nil(t, estimate.TotalUSD, window.name)
					}
					require.InDelta(t, cost, estimate.WindowCostUSD, 1e-9, window.name)
					require.Equal(t, requests, estimate.WindowRequests, window.name)
				}
			}

			settle("first", start.Add(2*time.Second), 2) // 晚于已确认起点，早于偏移后推算的起点。
			baseline := start.Add(2 * time.Minute)
			initial := observe(baseline, baseline.Add(time.Second), start, 40)
			settle("second", start.Add(3*time.Minute), 2)
			paired := start.Add(5 * time.Minute)
			observe(paired, paired.Add(time.Second), start, 44)
			assertEstimates(paired.Add(time.Second), "ready", 4, 2)
			settle("third", start.Add(6*time.Minute), 4)

			driftAt := start.Add(8 * time.Minute)
			driftEnded := driftAt.Add(8*time.Second + 654321*time.Nanosecond)
			rawStart := start.Add(7*time.Second + 123456789*time.Nanosecond)
			drift := observe(driftAt, driftEnded, rawStart, 52)
			insert(drift) // 相同代重放必须保持 verified，原始 reset_at 保留到微秒。
			for _, window := range windows {
				for _, key := range []string{window.startKey, window.endKey, window.idKey} {
					require.Equal(t, initial[key], drift[key], key)
				}
			}
			groups, err := repo.getOpenAIQuotaObservations(t.Context(), member, pool, driftEnded)
			require.NoError(t, err)
			for _, window := range windows {
				require.Len(t, groups[window.name], 3)
				for _, obs := range groups[window.name] {
					require.True(t, obs.Verified)
					require.Equal(t, start, obs.PeriodStart)
					require.Equal(t, start.Add(window.duration), obs.ResetAt)
					if obs.QueryEnded.Equal(driftEnded) {
						require.True(t, obs.ScheduleDrift)
						wantRaw := rawStart.Add(window.duration).Truncate(time.Microsecond)
						require.Equal(t, &wantRaw, obs.ObservedResetAt)
						require.Equal(t, 8.0, obs.CostUSD)
						require.Equal(t, int64(3), obs.Requests)
					} else {
						require.False(t, obs.ScheduleDrift)
					}
				}
			}
			assertEstimates(driftEnded, "ready", 8, 3)
			recovered := start.Add(10 * time.Minute)
			observe(recovered, recovered.Add(time.Second), start, 52)
			assertEstimates(recovered.Add(time.Second), "ready", 8, 3)

			newStart := start.Add(14 * time.Minute)
			newSchedule := start.Add(16 * time.Minute)
			first := observe(newSchedule, newSchedule.Add(time.Second), newStart, 53)
			for _, window := range windows {
				require.Equal(t, initial[window.idKey], first[window.idKey])
				require.Equal(t, initial[window.endKey], first[window.endKey])
			}
			assertEstimates(newSchedule.Add(time.Second), "ready", 8, 3)
			confirmed := newSchedule.Add(time.Minute)
			second := observe(confirmed, confirmed.Add(time.Second), newStart, 53)
			for _, window := range windows {
				require.NotEqual(t, initial[window.idKey], second[window.idKey])
				require.Equal(t, newStart.Format(time.RFC3339Nano), second[window.startKey])
				require.Equal(t, newStart.Add(window.duration).Format(time.RFC3339Nano), second[window.endKey])
			}
			assertEstimates(confirmed.Add(time.Second), "collecting", 0, 0)
			groups, err = repo.getOpenAIQuotaObservations(t.Context(), member, pool, confirmed.Add(time.Second))
			require.NoError(t, err)
			for _, window := range windows {
				require.Len(t, groups[window.name], 1)
				require.False(t, groups[window.name][0].ScheduleDrift)
				require.True(t, groups[window.name][0].Verified)
			}

			// The account keeps its confirmed start when the upstream schedule moves earlier.
			settle("before-confirmed-start", newStart.Add(-2*time.Second), 1)
			settle("establish-new-window-estimate", confirmed.Add(time.Minute), 2)
			paired = confirmed.Add(2 * time.Minute)
			observe(paired, paired.Add(time.Second), newStart, 57)
			assertEstimates(paired.Add(time.Second), "ready", 2, 1)

			earlyStart := newStart.Add(-7 * time.Second)
			for i, used := range []float64{57, 57, 61} {
				at := paired.Add(time.Duration(i+1) * 2 * time.Minute)
				ended := at.Add(time.Second)
				if i == 2 {
					settle("after-stable-early-reset", at.Add(-time.Minute), 2)
				}
				poll := observe(at, ended, earlyStart, used)
				insert(poll)
				groups, err := repo.getOpenAIQuotaObservations(t.Context(), member, pool, ended)
				require.NoError(t, err)
				got, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, pool, ended)
				require.NoError(t, err)
				for _, window := range windows {
					require.Equal(t, second[window.endKey], poll[window.endKey], window.name)
					require.Equal(t, second[window.startKey], poll[window.startKey], window.name)
					require.Equal(t, second[window.idKey], poll[window.idKey], window.name)
					var latest service.OpenAIQuotaObservation
					for _, obs := range groups[window.name] {
						if obs.QueryEnded.Equal(ended) {
							latest = obs
						}
					}
					require.True(t, latest.Verified, window.name)
					require.Equal(t, newStart, latest.PeriodStart, window.name)
					newReset := earlyStart.Add(window.duration)
					if i == 0 {
						require.True(t, latest.ScheduleDrift, window.name)
						require.Equal(t, &newReset, latest.ObservedResetAt, window.name)
						require.Equal(t, newStart.Add(window.duration), latest.ResetAt, window.name)
					} else {
						require.False(t, latest.ScheduleDrift, window.name)
						require.Nil(t, latest.ObservedResetAt, window.name)
						require.Equal(t, newReset, latest.ResetAt, window.name)
					}
					if i == 1 {
						require.Equal(t, "collecting", got[window.name].Status, window.name)
						require.Equal(t, 1, got[window.name].Samples, window.name)
						require.Nil(t, got[window.name].TotalUSD, window.name)
						continue
					}
					require.Equal(t, "ready", got[window.name].Status, window.name)
					require.NotNil(t, got[window.name].TotalUSD, window.name)
					require.InDelta(t, 50, *got[window.name].TotalUSD, 1e-9, window.name)
					if i == 2 {
						require.Equal(t, ended.Add(-2*time.Minute), *got[window.name].SampleFrom, window.name)
						require.Equal(t, ended, *got[window.name].SampleTo, window.name)
						require.Equal(t, 4.0, latest.CostUSD, window.name)
						require.Equal(t, int64(2), latest.Requests, window.name)
					}
				}
			}
		})
	}

	for _, test := range []struct {
		name   string
		change func([]service.OpenAIQuotaObservation)
		rows   int
		status string
	}{
		{"isolated legacy drift", nil, 5, "ready"},
		{"continuous idle sliding", func(obs []service.OpenAIQuotaObservation) {
			for i := 2; i <= 3; i++ {
				obs[i].UsedPercent = 0
				obs[i].PeriodStart = obs[i].QueryStarted
				obs[i].ResetAt = obs[i].QueryEnded.Add(7 * 24 * time.Hour)
			}
		}, 1, "collecting"},
		{"intervening rollover", func(obs []service.OpenAIQuotaObservation) {
			obs[2].ResetMarker = "/7d:reset:" + obs[2].QueryStarted.Format(time.RFC3339Nano)
			obs[2].UsedPercent = 0
			obs[2].PeriodStart = obs[2].QueryStarted
			obs[2].ResetAt = obs[2].PeriodStart.Add(7 * 24 * time.Hour)
		}, 2, "collecting"},
		{"unverified drift", func(obs []service.OpenAIQuotaObservation) { obs[2].Verified = false }, 2, "collecting"},
		{"unverified earlier neighbor", func(obs []service.OpenAIQuotaObservation) { obs[1].Verified = false }, 2, "collecting"},
		{"unverified later neighbor", func(obs []service.OpenAIQuotaObservation) { obs[3].Verified = false }, 2, "collecting"},
		{"usage drops to zero", func(obs []service.OpenAIQuotaObservation) { obs[2].UsedPercent = 0 }, 2, "collecting"},
		{"usage exceeds later reading", func(obs []service.OpenAIQuotaObservation) { obs[2].UsedPercent = 38 }, 2, "collecting"},
		{"isolated idle sliding", func(obs []service.OpenAIQuotaObservation) {
			obs[0].UsedPercent, obs[1].UsedPercent, obs[2].UsedPercent = 0, 0, 0
			obs[2].ResetAt = obs[2].QueryEnded.Add(7 * 24 * time.Hour)
		}, 2, "collecting"},
		{"missing period ID", func(obs []service.OpenAIQuotaObservation) {
			for i := range obs {
				obs[i].ResetMarker = "/"
			}
		}, 2, "collecting"},
	} {
		t.Run(test.name, func(t *testing.T) {
			at := time.Date(2026, 11, 30, 6, 59, 39, 0, time.FixedZone("SGT", 8*60*60)).UTC()
			start := at.Add(-24 * time.Hour)
			reset := start.Add(7 * 24 * time.Hour)
			percents := []float64{30, 34, 36, 37, 38}
			costs := []float64{8, 10, 8, 12, 13}
			requests := []int64{8, 10, 8, 12, 13}
			var readings []service.OpenAIQuotaObservation
			for i, offset := range []time.Duration{-time.Minute, 0, 72 * time.Second, 135 * time.Second, 3 * time.Minute} {
				ended := at.Add(offset)
				readings = append(readings, service.OpenAIQuotaObservation{
					MemberIdentity: test.name, Pool: "main", Window: "7d", Plan: "business", Present: true, Verified: true,
					WindowSeconds: 604800, QueryStarted: ended.Add(-time.Second), QueryEnded: ended,
					PeriodStart: start, ResetAt: reset, ResetMarker: "/7d:" + start.Format(time.RFC3339Nano),
					UsedPercent: percents[i], CostUSD: costs[i], Requests: requests[i],
				})
			}
			readings[2].ResetAt = reset.Add(7 * time.Second)
			readings[2].PeriodStart = start.Add(7 * time.Second)
			if test.change != nil {
				test.change(readings)
			}
			for _, reading := range readings {
				reading.Workloads = map[string]float64{"model:standard:price": reading.CostUSD}
				insertStoredQuotaTestReading(t, db, reading)
			}
			now := readings[len(readings)-1].QueryEnded
			groups, err := repo.getOpenAIQuotaObservations(t.Context(), test.name, "main", now)
			require.NoError(t, err)
			require.Len(t, groups["7d"], test.rows)
			got, err := repo.GetOpenAIQuotaEstimates(t.Context(), test.name, "main", now)
			require.NoError(t, err)
			estimate := got["7d"]
			require.Equal(t, test.status, estimate.Status)
			if test.status == "ready" {
				require.NotNil(t, estimate.TotalUSD)
				require.InDelta(t, 50, *estimate.TotalUSD, 1e-9)
				require.Equal(t, readings[0].QueryEnded, *estimate.SampleFrom)
				require.Equal(t, readings[1].QueryEnded, *estimate.SampleTo)
				require.Equal(t, 4, estimate.Samples)
			} else {
				require.Nil(t, estimate.TotalUSD)
			}
		})
	}
}

func TestOpenAIQuotaObservationsConfirmedBoundaryWithUnchangedPeriodID(t *testing.T) {
	const week = 7 * 24 * time.Hour
	oldStart := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	oldEnd := oldStart.Add(week)
	for _, repairStale := range []bool{false, true} {
		name := "reset_time_confirmed"
		if repairStale {
			name = "stale_boundary_repaired"
		}
		t.Run(name, func(t *testing.T) {
			db := consumptionTestDB(t)
			account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			member := service.OpenAIConsumptionIdentity(account)
			poll := func(at, end time.Time, used float64) map[string]any {
				updates := weeklyQuotaTestPoll(at, end, int(week.Seconds()), used)
				updates["codex_wham_member_identity"] = member
				return updates
			}
			firstAt, previousAt, currentAt := oldStart.Add(time.Hour), oldStart.Add(2*time.Hour), oldStart.Add(3*time.Hour)
			newStart := oldStart.Add(90 * time.Minute)
			newEnd := newStart.Add(week)
			var previous map[string]any
			wantReason := name
			if repairStale {
				previous = poll(previousAt, newEnd, 10)
				require.NotNil(t, service.ApplyOpenAIWeeklyReset(nil, previous))
				previous[service.OpenAIWeeklyPeriodStartKey] = oldStart.Format(time.RFC3339Nano)
				previous[service.OpenAIWeeklyPeriodEndKey] = oldEnd.Format(time.RFC3339Nano)
				// 共享仓储仍有旧边界，账号追踪器已记录新排期。
				stored := poll(previousAt, oldEnd, 10)
				for _, key := range []string{service.OpenAIWeeklyPeriodStartKey, service.OpenAIWeeklyPeriodEndKey, service.OpenAIWeeklyPeriodIDKey} {
					stored[key] = previous[key]
				}
				insertQuotaTestUpdates(t, db, account, stored)
				wantReason = "new_weekly_schedule_confirmed"
			} else {
				first := poll(firstAt, oldEnd, 40)
				require.NotNil(t, service.ApplyOpenAIWeeklyReset(nil, first))
				insertQuotaTestUpdates(t, db, account, first)
				previous = poll(previousAt, oldEnd, 0)
				reset := service.ApplyOpenAIWeeklyReset(first, previous)
				require.NotNil(t, reset)
				require.Equal(t, "usage_reset_observed", reset.Reason)
				require.Equal(t, "7d:reset:"+previousAt.Add(time.Second).Format(time.RFC3339Nano), previous[service.OpenAIWeeklyPeriodIDKey])
				insertQuotaTestUpdates(t, db, account, previous)
			}
			prior := loadWeeklyQuotaTestReading(t, db, member, previousAt.Add(time.Second))
			require.True(t, prior.Verified)
			require.False(t, prior.ScheduleDrift)
			require.Equal(t, oldEnd, prior.ResetAt)

			current := poll(currentAt, newEnd, 11)
			event := service.ApplyOpenAIWeeklyReset(previous, current)
			require.NotNil(t, event)
			require.Equal(t, wantReason, event.Reason)
			require.Equal(t, previous[service.OpenAIWeeklyPeriodIDKey], current[service.OpenAIWeeklyPeriodIDKey])
			require.Equal(t, newEnd.Format(time.RFC3339Nano), current[service.OpenAIWeeklyPeriodEndKey])
			insertQuotaTestUpdates(t, db, account, current)
			// 同代第二个账号的确认起点相差 1s，仍按首条已落库的边界去重。
			other := *account
			other.ID++
			current[service.OpenAIWeeklyPeriodStartKey] = newStart.Add(time.Second).Format(time.RFC3339Nano)
			insertQuotaTestUpdates(t, db, &other, current)
			got := loadWeeklyQuotaTestReading(t, db, member, currentAt.Add(time.Second))
			require.True(t, got.Verified)
			require.False(t, got.ScheduleDrift)
			require.Nil(t, got.ObservedResetAt)
			require.Equal(t, prior.ResetMarker, got.ResetMarker)
			require.Equal(t, newEnd, got.ResetAt)
			require.Equal(t, newStart, got.PeriodStart)
		})
	}
	t.Run("reset_time_confirmed_after_drift", func(t *testing.T) {
		db := consumptionTestDB(t)
		account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
		member := service.OpenAIConsumptionIdentity(account)
		poll := func(at, end time.Time, used float64) map[string]any {
			updates := weeklyQuotaTestPoll(at, end, int(week.Seconds()), used)
			updates["codex_wham_member_identity"] = member
			return updates
		}
		firstAt, zeroAt, driftAt, confirmAt := oldStart.Add(time.Hour), oldStart.Add(2*time.Hour), oldStart.Add(2*time.Hour+10*time.Minute), oldStart.Add(3*time.Hour)
		first := poll(firstAt, oldEnd, 40)
		require.NotNil(t, service.ApplyOpenAIWeeklyReset(nil, first))
		insertQuotaTestUpdates(t, db, account, first)

		zero := poll(zeroAt, oldEnd, 0)
		reset := service.ApplyOpenAIWeeklyReset(first, zero)
		require.NotNil(t, reset)
		require.Equal(t, "usage_reset_observed", reset.Reason)
		insertQuotaTestUpdates(t, db, account, zero)

		// 归零后先收到一条落在归零证据区间外的偏移排期，仓储记为漂移并保留旧锚点。
		driftEnd := oldEnd.Add(20 * time.Second)
		drift := poll(driftAt, driftEnd, 5)
		service.ApplyOpenAIWeeklyReset(zero, drift)
		insertQuotaTestUpdates(t, db, account, drift)
		prior := loadWeeklyQuotaTestReading(t, db, member, driftAt.Add(time.Second))
		require.True(t, prior.Verified)
		require.True(t, prior.ScheduleDrift)
		require.Equal(t, oldEnd, prior.ResetAt)

		// 下一轮上报落在归零证据区间内的真实新排期，状态机沿用周期 ID 确认新边界。
		newStart := oldStart.Add(90 * time.Minute)
		newEnd := newStart.Add(week)
		confirm := poll(confirmAt, newEnd, 11)
		event := service.ApplyOpenAIWeeklyReset(drift, confirm)
		require.NotNil(t, event)
		require.Equal(t, "reset_time_confirmed", event.Reason)
		require.Equal(t, zero[service.OpenAIWeeklyPeriodIDKey], confirm[service.OpenAIWeeklyPeriodIDKey])
		insertQuotaTestUpdates(t, db, account, confirm)

		got := loadWeeklyQuotaTestReading(t, db, member, confirmAt.Add(time.Second))
		require.True(t, got.Verified)
		require.False(t, got.ScheduleDrift)
		require.Nil(t, got.ObservedResetAt)
		require.Equal(t, prior.ResetMarker, got.ResetMarker)
		require.Equal(t, newEnd, got.ResetAt)
		require.Equal(t, newStart, got.PeriodStart)
	})
}

func TestOpenAIQuotaObservationsClassifyDriftAfterOrdering(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	end := start.Add(7 * 24 * time.Hour)
	at := start.Add(time.Hour)
	reading := func(member string, queryStarted, queryEnded time.Time, used, cost float64) service.OpenAIQuotaObservation {
		return service.OpenAIQuotaObservation{
			MemberIdentity: member, Pool: "main", Window: "7d", Plan: "business", Present: true, Verified: true,
			QueryStarted: queryStarted, QueryEnded: queryEnded, PeriodStart: start, ResetAt: end,
			ResetMarker: "/7d:" + start.Format(time.RFC3339Nano), WindowSeconds: 604800, UsedPercent: used,
			CostUSD: cost, Requests: int64(cost), Workloads: map[string]float64{"model:standard:price": cost},
		}
	}
	t.Run("flagged drift cannot bracket a confirmed boundary", func(t *testing.T) {
		for _, driftIndex := range []int{1, 2, 3} {
			member := fmt.Sprintf("drift-at-%d", driftIndex+1)
			var readings []service.OpenAIQuotaObservation
			for i, used := range []float64{30, 34, 36, 39} {
				query := at.Add(time.Duration(i) * time.Minute)
				readings = append(readings, reading(member, query, query.Add(time.Second), used, float64(10+i)))
			}
			earlierReset := end.Add(-7 * time.Second)
			readings[2].ResetAt = earlierReset
			readings[driftIndex].ScheduleDrift, readings[driftIndex].ObservedResetAt = true, &earlierReset
			for _, observation := range readings {
				insertStoredQuotaTestReading(t, db, observation)
			}

			now := readings[3].QueryEnded
			groups, err := repo.getOpenAIQuotaObservations(t.Context(), member, "main", now)
			require.NoError(t, err)
			require.Len(t, groups["7d"], 1, member)
			require.Equal(t, now, groups["7d"][0].QueryEnded)
			estimates, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", now)
			require.NoError(t, err)
			estimate, direct := estimates["7d"], service.EstimateOpenAIQuota(readings, now)
			require.Equal(t, "collecting", estimate.Status)
			require.Nil(t, estimate.TotalUSD)
			require.Equal(t, direct.Samples, estimate.Samples)
			require.Equal(t, direct.UpdatedAt, estimate.UpdatedAt)
		}
	})
	t.Run("overlapping refresh and duplicate query start", func(t *testing.T) {
		const member = "overlapping-refresh"
		first, slow, latest := at, at.Add(time.Minute), at.Add(2*time.Minute)
		prior := reading(member, first.Add(-time.Minute), first.Add(-time.Minute+300*time.Millisecond), 30, 8)
		initial := reading(member, first, first.Add(300*time.Millisecond), 34, 10)
		slowDrift := reading(member, slow, slow.Add(7*time.Second), 36, 8)
		slowDrift.ResetAt, slowDrift.PeriodStart = end.Add(7*time.Second), start.Add(7*time.Second)
		fast := reading(member, slow.Add(time.Second), slow.Add(1300*time.Millisecond), 38, 12)
		last := reading(member, latest, latest.Add(300*time.Millisecond), 39, 13)
		duplicate := reading(member, slow, slow.Add(200*time.Millisecond), 35, 11)
		future := reading(member, latest, latest.Add(time.Second), 40, 14)
		readings := []service.OpenAIQuotaObservation{initial, duplicate, fast, slowDrift, last, future}
		for _, observation := range readings {
			insertStoredQuotaTestReading(t, db, observation)
		}

		now := last.QueryEnded
		assertEstimate := func(wantStatus string, wantEnds []time.Time) *service.OpenAIQuotaEstimate {
			t.Helper()
			groups, err := repo.getOpenAIQuotaObservations(t.Context(), member, "main", now)
			require.NoError(t, err)
			var ends []time.Time
			for _, observation := range groups["7d"] {
				ends = append(ends, observation.QueryEnded)
			}
			require.ElementsMatch(t, wantEnds, ends)
			estimates, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", now)
			require.NoError(t, err)
			got := estimates["7d"]
			require.Equal(t, wantStatus, got.Status)
			require.Equal(t, service.EstimateOpenAIQuota(readings, now), got)
			return got
		}
		ends := []time.Time{initial.QueryEnded, slowDrift.QueryEnded, last.QueryEnded}
		assertEstimate("collecting", ends)
		insertStoredQuotaTestReading(t, db, prior)
		readings = append(readings, prior)
		got := assertEstimate("ready", append(ends, prior.QueryEnded))
		require.Equal(t, 3, got.Samples)
		require.Equal(t, &prior.QueryEnded, got.SampleFrom)
		require.Equal(t, &initial.QueryEnded, got.SampleTo)
		require.NotNil(t, got.TotalUSD)
		require.InDelta(t, 50, *got.TotalUSD, 1e-9)
	})
}

func TestOpenAIQuotaObservationsDoNotAnchorToLegacyIsolatedDrift(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	member := service.OpenAIConsumptionIdentity(account)
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	end := start.Add(7 * 24 * time.Hour)
	raw := end.Add(7 * time.Second)
	marker := "7d:" + start.Format(time.RFC3339Nano)
	var pairEnd time.Time
	for i, used := range []float64{30, 34, 36, 38} {
		at := start.Add(time.Hour + time.Duration(i)*time.Minute)
		cmd := consumptionCommand(fmt.Sprintf("legacy-drift-%d", i))
		cmd.BalanceCost = 0
		entry := cmd.OpenAIConsumption
		entry.MemberIdentity = member
		entry.PricingAt, entry.CompletedAt = at.Add(-2*time.Second), at.Add(-time.Second)
		entry.CostUSD, entry.Parts[0].CostUSD = 2, 2
		_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
		require.NoError(t, err)
		updates := weeklyQuotaTestPoll(at, end, 604800, used)
		updates[service.OpenAIWeeklyPeriodIDKey] = marker
		updates[service.OpenAIWeeklyPeriodStartKey] = start.Format(time.RFC3339Nano)
		updates[service.OpenAIWeeklyPeriodEndKey] = end.Format(time.RFC3339Nano)
		if used == 36 {
			reading := service.BuildOpenAIQuotaObservations(account, updates)[1]
			reading.ResetAt, reading.PeriodStart = raw, start.Add(7*time.Second)
			insertStoredQuotaTestReading(t, db, reading)
			continue
		}
		insertQuotaTestUpdates(t, db, account, updates)
		if used == 34 {
			pairEnd = at.Add(time.Second)
		}
	}
	at := start.Add(time.Hour + 4*time.Minute)
	updates := weeklyQuotaTestPoll(at, raw, 604800, 40)
	updates[service.OpenAIWeeklyPeriodIDKey] = marker
	insertQuotaTestUpdates(t, db, account, updates)
	now := at.Add(time.Second)
	stored := loadWeeklyQuotaTestReading(t, db, member, now)
	require.True(t, stored.Verified)
	require.True(t, stored.ScheduleDrift)
	require.Equal(t, &raw, stored.ObservedResetAt)
	require.Equal(t, end, stored.ResetAt)
	require.Equal(t, start, stored.PeriodStart)
	groups, err := repo.getOpenAIQuotaObservations(t.Context(), member, "main", now)
	require.NoError(t, err)
	require.Len(t, groups["7d"], 5)
	estimates, err := repo.GetOpenAIQuotaEstimates(t.Context(), member, "main", now)
	require.NoError(t, err)
	require.Equal(t, "ready", estimates["7d"].Status)
	require.Equal(t, &pairEnd, estimates["7d"].SampleTo)
	require.NotNil(t, estimates["7d"].TotalUSD)
	require.InDelta(t, 50, *estimates["7d"].TotalUSD, 1e-9)
}

func TestOpenAIQuotaObservationsInterruptedScheduleConfirmation(t *testing.T) {
	for _, present := range []bool{false, true} {
		name := "absent"
		if present {
			name = "unverified"
		}
		t.Run(name, func(t *testing.T) {
			db := consumptionTestDB(t)
			account := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			member := service.OpenAIConsumptionIdentity(account)
			start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
			end := start.Add(7 * 24 * time.Hour)
			raw := end.Add(7 * time.Second)
			poll := func(minute int, reset, savedStart time.Time) map[string]any {
				at := start.Add(time.Hour + time.Duration(minute)*time.Minute)
				updates := weeklyQuotaTestPoll(at, reset, 604800, 40)
				updates[service.OpenAIWeeklyPeriodIDKey] = "7d:" + start.Format(time.RFC3339Nano)
				updates[service.OpenAIWeeklyPeriodStartKey] = savedStart.Format(time.RFC3339Nano)
				updates[service.OpenAIWeeklyPeriodEndKey] = end.Format(time.RFC3339Nano)
				return updates
			}
			insertQuotaTestUpdates(t, db, account, poll(0, end, start))
			insertQuotaTestUpdates(t, db, account, poll(1, raw, start))
			gap := poll(2, end, start)
			gap["codex_wham_7d_window_present"] = present
			gap["codex_wham_member_matched"] = false
			insertQuotaTestUpdates(t, db, account, gap)
			for _, minute := range []int{1, 3} {
				if minute == 3 {
					insertQuotaTestUpdates(t, db, account, poll(minute, raw, start))
				}
				reading := loadWeeklyQuotaTestReading(t, db, member, start.Add(time.Hour+time.Duration(minute)*time.Minute+time.Second))
				require.True(t, reading.Verified)
				require.True(t, reading.ScheduleDrift)
				require.Equal(t, &raw, reading.ObservedResetAt)
				require.Equal(t, end, reading.ResetAt)
				require.Equal(t, start, reading.PeriodStart)
			}
			gapReading := loadWeeklyQuotaTestReading(t, db, member, start.Add(time.Hour+2*time.Minute+time.Second))
			require.Equal(t, present, gapReading.Present)
			require.False(t, gapReading.Verified)

			// 缺口后的第三个相同读数才和前一轮连续，同代重放保留首次确认的累计起点。
			insertQuotaTestUpdates(t, db, account, poll(4, raw, start))
			other := *account
			other.ID++
			insertQuotaTestUpdates(t, db, &other, poll(4, raw, start.Add(8*time.Second)))
			confirmed := loadWeeklyQuotaTestReading(t, db, member, start.Add(time.Hour+4*time.Minute+time.Second))
			require.True(t, confirmed.Verified)
			require.False(t, confirmed.ScheduleDrift)
			require.Nil(t, confirmed.ObservedResetAt)
			require.Equal(t, raw, confirmed.ResetAt)
			require.Equal(t, start.Add(7*time.Second), confirmed.PeriodStart)
		})
	}
}

func TestOpenAIQuotaObservationsSharedScheduleDriftGeneration(t *testing.T) {
	for _, test := range []struct {
		name        string
		anchorShift time.Duration
		wantDrift   bool
	}{
		{"shared anchor E+1s", time.Second, false},
		{"shared anchor E", 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := consumptionTestDB(t)
			accountA := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			accountB := *accountA
			accountB.ID = 4
			member := service.OpenAIConsumptionIdentity(accountA)
			start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
			end := start.Add(7 * 24 * time.Hour)
			anchor := end.Add(test.anchorShift)
			raw := end.Add(6 * time.Second)
			poll := func(at, savedEnd, reset time.Time) map[string]any {
				return map[string]any{
					"codex_wham_query_started_at": at.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano),
					"codex_wham_pool": "main", "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
					"codex_wham_7d_window_present": true, "codex_wham_7d_window_seconds": 604800, "codex_wham_7d_used_percent": 40.0,
					"codex_wham_7d_reset_at": reset.Format(time.RFC3339Nano), "codex_wham_7d_reported_reset_at": int(reset.Unix()),
					service.OpenAIWeeklyPeriodStartKey: start.Format(time.RFC3339Nano),
					service.OpenAIWeeklyPeriodEndKey:   savedEnd.Format(time.RFC3339Nano),
					service.OpenAIWeeklyPeriodIDKey:    "7d:" + start.Format(time.RFC3339Nano),
				}
			}
			insert := func(account *service.Account, updates map[string]any) {
				t.Helper()
				tx, err := db.BeginTx(t.Context(), nil)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback() }()
				require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, updates))
				require.NoError(t, tx.Commit())
			}
			load := func(at time.Time) service.OpenAIQuotaObservation {
				t.Helper()
				var data []byte
				generation := at.Add(time.Second).Format(time.RFC3339Nano)
				require.NoError(t, db.QueryRow(`SELECT reading FROM openai_quota_observations WHERE member_identity=$1 AND pool='main' AND window_kind='7d' AND generation=$2`, member, generation).Scan(&data))
				var obs service.OpenAIQuotaObservation
				require.NoError(t, json.Unmarshal(data, &obs))
				return obs
			}
			insert(accountA, poll(start.Add(2*time.Minute), anchor, anchor))
			at := start.Add(5 * time.Minute)
			updatesA := poll(at, end, raw)
			updatesB := poll(at, end.Add(time.Second), raw)
			require.True(t, service.BuildOpenAIQuotaObservations(accountA, updatesA)[1].ScheduleDrift)
			require.False(t, service.BuildOpenAIQuotaObservations(&accountB, updatesB)[1].ScheduleDrift)
			insert(accountA, updatesA)
			first := load(at)
			insert(&accountB, updatesB)
			obs := load(at)
			require.Equal(t, first, obs)
			require.True(t, obs.Verified)
			require.Equal(t, anchor, obs.ResetAt)
			require.Equal(t, start, obs.PeriodStart)
			require.Equal(t, test.wantDrift, obs.ScheduleDrift)
			if test.wantDrift {
				require.Equal(t, &raw, obs.ObservedResetAt)
			} else {
				require.Nil(t, obs.ObservedResetAt)
			}

			for _, conflict := range []struct {
				suffix string
				change func(map[string]any)
			}{
				{"different used percent", func(update map[string]any) { update["codex_wham_7d_used_percent"] = 41.0 }},
				{"different plan", func(update map[string]any) { update["codex_wham_plan_type"] = "pro" }},
				{"different raw reset", func(update map[string]any) {
					otherReset := raw.Add(7 * time.Second)
					update["codex_wham_7d_reset_at"] = otherReset.Format(time.RFC3339Nano)
					update["codex_wham_7d_reported_reset_at"] = int(otherReset.Unix())
				}},
			} {
				t.Run(conflict.suffix, func(t *testing.T) {
					at = at.Add(time.Minute)
					original := poll(at, end, raw)
					insert(accountA, original)
					require.True(t, load(at).Verified)
					different := poll(at, end.Add(time.Second), raw)
					conflict.change(different)
					insert(&accountB, different)
					require.False(t, load(at).Verified)
					insert(accountA, original)
					require.False(t, load(at).Verified, "重放不能覆盖原有同代冲突")
				})
			}
		})
	}
	for _, healedFirst := range []bool{true, false} {
		name := "staggered_self_heal_healed_first"
		if !healedFirst {
			name = "staggered_self_heal_stale_first"
		}
		t.Run(name, func(t *testing.T) {
			db := consumptionTestDB(t)
			accountA := &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			accountB := *accountA
			accountB.ID = 4
			member := service.OpenAIConsumptionIdentity(accountA)
			oldStart := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
			oldEnd := oldStart.Add(7 * 24 * time.Hour)
			newStart := oldStart.Add(7 * time.Second)
			newEnd := oldEnd.Add(7 * time.Second)
			periodID := "7d:" + oldStart.Format(time.RFC3339Nano)
			makePoll := func(at, savedStart, savedEnd, reset time.Time) map[string]any {
				return map[string]any{
					"codex_wham_query_started_at": at.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano),
					"codex_wham_pool": "main", "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
					"codex_wham_7d_window_present": true, "codex_wham_7d_window_seconds": 604800, "codex_wham_7d_used_percent": 40.0,
					"codex_wham_7d_reset_at": reset.Format(time.RFC3339Nano), "codex_wham_7d_reported_reset_at": int(reset.Unix()),
					service.OpenAIWeeklyPeriodStartKey: savedStart.Format(time.RFC3339Nano),
					service.OpenAIWeeklyPeriodEndKey:   savedEnd.Format(time.RFC3339Nano),
					service.OpenAIWeeklyPeriodIDKey:    periodID,
				}
			}
			// 账号 A 已自愈到 newStart/newEnd 并写入共享账本，账号 B 仍停留在 oldStart/oldEnd。
			insertQuotaTestUpdates(t, db, accountA, makePoll(oldStart.Add(2*time.Minute), newStart, newEnd, newEnd))
			at := oldStart.Add(5 * time.Minute)
			healedUpdates := makePoll(at, newStart, newEnd, newEnd)
			staleUpdates := makePoll(at, oldStart, oldEnd, newEnd)
			if healedFirst {
				insertQuotaTestUpdates(t, db, accountA, healedUpdates)
				insertQuotaTestUpdates(t, db, &accountB, staleUpdates)
			} else {
				insertQuotaTestUpdates(t, db, &accountB, staleUpdates)
				insertQuotaTestUpdates(t, db, accountA, healedUpdates)
			}
			got := loadWeeklyQuotaTestReading(t, db, member, at.Add(time.Second))
			require.True(t, got.Verified, "同成员重复账号自愈进度不同步时不得将同代观测误标为冲突")
			require.False(t, got.ScheduleDrift)
			require.Nil(t, got.ObservedResetAt)
			require.Equal(t, newEnd, got.ResetAt)
		})
	}
}
