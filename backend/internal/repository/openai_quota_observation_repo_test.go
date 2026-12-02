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
	updates := map[string]any{
		"codex_wham_query_started_at": at.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": at.Add(time.Second).Format(time.RFC3339Nano),
		"codex_wham_pool": "main", "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
		"codex_wham_7d_window_present": true, "codex_wham_7d_reset_at": reset.Format(time.RFC3339Nano), "codex_wham_7d_reported_reset_at": int(reset.Unix()),
		"codex_wham_7d_window_seconds": seconds, "codex_wham_7d_used_percent": used,
	}
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	require.NoError(t, insertOpenAIQuotaObservations(t.Context(), tx, account, updates))
	require.NoError(t, tx.Commit())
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
