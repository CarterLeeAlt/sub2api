//go:build unit

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

type quotaArchiveFixture struct {
	db      *sql.DB
	repo    *usageLogRepository
	account *service.Account
	member  string
	at      time.Time
}

func newQuotaArchiveFixture(t *testing.T) *quotaArchiveFixture {
	t.Helper()
	db := consumptionTestDB(t)
	f := &quotaArchiveFixture{db: db, repo: &usageLogRepository{sql: db}, at: time.Now().UTC().Truncate(time.Second).Add(-91 * 24 * time.Hour)}
	f.account = &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	f.member = service.OpenAIConsumptionIdentity(f.account)
	for i, cost := range []float64{4, 6} {
		cmd := consumptionCommand(fmt.Sprintf("baseline-%d", i))
		cmd.BalanceCost = 0
		entry := cmd.OpenAIConsumption
		entry.MemberIdentity = f.member
		entry.PricingAt = f.at.Add(time.Duration(i)*time.Hour + 10*time.Minute)
		entry.CompletedAt = entry.PricingAt.Add(time.Minute)
		entry.CostUSD, entry.Parts[0].CostUSD = cost, cost
		_, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), cmd)
		require.NoError(t, err)
	}
	for i, percent := range []float64{40, 48, 60} {
		insertQuotaTestObservation(t, db, f.account, f.at.Add(time.Duration(i)*time.Hour), f.at.Add(5*24*time.Hour), 604800, percent)
	}
	return f
}

func (f *quotaArchiveFixture) estimate(t *testing.T) *service.OpenAIQuotaEstimate {
	t.Helper()
	// 用原采样时刻回读，核对归档前后同一组观测的质量。
	got, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", f.at.Add(2*time.Hour+time.Second))
	require.NoError(t, err)
	return got["7d"]
}

func TestOpenAIConsumptionArchivePreservesInvocationQuality(t *testing.T) {
	for _, tc := range []struct {
		name, status, pool            string
		started, finished             time.Duration
		boundary, incomplete, pending int64
		unverified                    bool
	}{
		{"已结算跨采样", "settled", "main", -time.Minute, 121 * time.Minute, 3, 0, 0, false},
		{"无用量跨采样", "unmetered", "main", -time.Minute, 121 * time.Minute, 3, 0, 0, false},
		{"周期内缺失用量", "unmetered", "main", 20 * time.Minute, 30 * time.Minute, 0, 2, 0, false},
		{"基线之前缺失用量", "unmetered", "main", -3 * time.Minute, -2 * time.Minute, 0, 3, 0, false},
		{"缺少终态", "pending", "main", -time.Minute, 0, 0, 0, 3, true},
		{"没有冻结用量", "awaiting", "main", -time.Minute, 30 * time.Minute, 0, 0, 3, true},
		{"未确定额度池", "pending", "all", -time.Minute, 0, 0, 0, 3, true},
		{"Spark不影响主池", "pending", "spark", -time.Minute, 0, 0, 0, 0, false},
		{"未实际调用", "ignored", "main", -time.Minute, 121 * time.Minute, 0, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaArchiveFixture(t)
			require.NoError(t, f.repo.BeginOpenAIConsumption(t.Context(), "expired", 3, f.member, tc.pool, f.at.Add(tc.started)))
			if tc.status != "pending" {
				require.NoError(t, f.repo.FinishOpenAIConsumption(t.Context(), "expired", tc.pool, tc.status, f.at.Add(tc.finished), nil))
			}
			before := f.estimate(t)
			if tc.status == "pending" || tc.status == "awaiting" {
				count, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, true)
				require.NoError(t, err)
				require.Zero(t, count, "未证实结束的调用必须留待归属恢复，不能按年龄归档")
				require.Equal(t, before, f.estimate(t))
				return
			}
			for _, expectedCount := range []int64{1, 0} {
				count, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, true)
				require.NoError(t, err)
				require.Equal(t, expectedCount, count)
				after := f.estimate(t)
				if tc.unverified {
					require.Equal(t, "pending_usage", before.Reason)
					require.Equal(t, "unverified_observation", after.Reason)
					require.Nil(t, before.TotalUSD)
					require.Nil(t, after.TotalUSD)
				} else {
					require.Equal(t, before, after, "归档不能使观测变可靠或改变已有费用累计")
				}
				var boundary, incomplete, pending int64
				var verified bool
				require.NoError(t, f.db.QueryRow(`SELECT SUM((reading->>'boundary')::bigint),SUM(incomplete),SUM((reading->>'pending')::bigint),bool_and((reading->>'verified')::boolean)
				 FROM openai_quota_observations WHERE member_identity=$1 AND pool='main' AND window_kind='7d'`, f.member).Scan(&boundary, &incomplete, &pending, &verified))
				require.Equal(t, tc.boundary, boundary)
				require.Equal(t, tc.incomplete, incomplete)
				require.Equal(t, tc.pending, pending)
				require.Equal(t, !tc.unverified, verified)
			}
		})
	}
}

func TestOpenAIConsumptionArchiveAddsDynamicAndPermanentMissingUsage(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	for i := range 2 {
		id := fmt.Sprintf("missing-%d", i)
		require.NoError(t, f.repo.BeginOpenAIConsumption(t.Context(), id, 3, f.member, "main", f.at.Add(-3*time.Minute)))
		require.NoError(t, f.repo.FinishOpenAIConsumption(t.Context(), id, "main", "unmetered", f.at.Add(-2*time.Minute), nil))
		before := f.estimate(t)
		require.Equal(t, int64(i+1), before.IncompleteRequests)
		count, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, true)
		require.NoError(t, err)
		require.Equal(t, int64(1), count)
		require.Equal(t, before, f.estimate(t), "永久缺口应与尚未归档的缺口相加")
	}
	// 同一代正常重试不因永久计数与新观测的零计数不同而被误判为冲突。
	insertQuotaTestObservation(t, f.db, f.account, f.at.Add(2*time.Hour), f.at.Add(5*24*time.Hour), 604800, 60)
	got := f.estimate(t)
	require.Equal(t, "ready", got.Status)
	require.Equal(t, int64(2), got.IncompleteRequests)
	require.InDelta(t, 50, *got.TotalUSD, 1e-10)
}

func TestOpenAIConsumptionArchivePreservesUntrackedDetailBoundary(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	cmd := consumptionCommand("without-invocation")
	cmd.BalanceCost = 0
	cmd.OpenAIConsumption.MemberIdentity = f.member
	cmd.OpenAIConsumption.PricingAt = f.at.Add(-time.Minute)
	cmd.OpenAIConsumption.CompletedAt = f.at.Add(121 * time.Minute)
	_, err := NewUsageBillingRepository(nil, f.db).Apply(t.Context(), cmd)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1 WHERE request_id=$2`, f.at, cmd.RequestID)
	require.NoError(t, err)
	before := f.estimate(t)
	require.Equal(t, "boundary_overlap", before.Reason)
	for _, expectedCount := range []int64{1, 0} {
		count, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, false)
		require.NoError(t, err)
		require.Equal(t, expectedCount, count)
		require.Equal(t, before, f.estimate(t))
	}
	var claims, prices int
	var balance, cost float64
	require.NoError(t, f.db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption_claims),(SELECT count(*) FROM openai_consumption_prices),
	 (SELECT balance FROM users WHERE id=1),(SELECT SUM(cost_usd) FROM openai_consumption_daily)`).Scan(&claims, &prices, &balance, &cost))
	require.Equal(t, 3, claims)
	require.Equal(t, 1, prices)
	require.Equal(t, 100.0, balance)
	require.InDelta(t, 10.2, cost, 1e-10)
}

func TestOpenAIConsumptionArchiveKeepsFrozenRecoveryBacklog(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	old := time.Now().UTC().Truncate(time.Second).Add(-91 * 24 * time.Hour)
	for i := range 101 {
		entry := consumptionCommand(fmt.Sprintf("backlog-%03d", i)).OpenAIConsumption
		entry.InvocationID = fmt.Sprintf("backlog-%03d", i)
		entry.PricingAt, entry.CompletedAt = old.Add(-time.Minute), old
		require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), entry.InvocationID, 3, entry.MemberIdentity, entry.Pool, entry.PricingAt))
		require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), entry.InvocationID, entry.Pool, "awaiting", old, entry))
	}
	for i, wantAwaiting := range []int{1, 0} {
		require.NoError(t, pruneOpenAIConsumption(t.Context(), db))
		var awaiting, details, claims, prices int
		var balance float64
		require.NoError(t, db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption_invocations WHERE status='awaiting'),
		 (SELECT count(*) FROM openai_consumption),(SELECT count(*) FROM openai_consumption_claims),
		 (SELECT count(*) FROM openai_consumption_prices),(SELECT balance FROM users WHERE id=1)`).Scan(&awaiting, &details, &claims, &prices, &balance))
		require.Equal(t, wantAwaiting, awaiting)
		require.Equal(t, 100+i, details, "迟到恢复的明细从实际入账时间计算保留期")
		require.Equal(t, 100+i, claims)
		require.Equal(t, 1, prices)
		require.Equal(t, 100.0, balance)
	}
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(101), stats.Requests)
	require.InDelta(t, 20.2, stats.CostUSD, 1e-8)
}

func TestOpenAIConsumptionArchiveRollbackKeepsQualityAndInvocation(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	require.NoError(t, f.repo.BeginOpenAIConsumption(t.Context(), "rollback", 3, f.member, "main", f.at.Add(-time.Minute)))
	require.NoError(t, f.repo.FinishOpenAIConsumption(t.Context(), "rollback", "main", "unmetered", f.at.Add(121*time.Minute), nil))
	before := f.estimate(t)
	_, err := f.db.Exec(`CREATE FUNCTION reject_archive() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'archive rejected'; END $$;
	 CREATE TRIGGER reject_archive BEFORE DELETE ON openai_consumption_invocations FOR EACH ROW EXECUTE FUNCTION reject_archive()`)
	require.NoError(t, err)
	_, err = archiveOpenAIConsumptionBatch(t.Context(), f.db, true)
	require.ErrorContains(t, err, "archive rejected")
	var remaining int
	var boundary int64
	require.NoError(t, f.db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption_invocations),SUM((reading->>'boundary')::bigint)
	 FROM openai_quota_observations WHERE window_kind='7d'`).Scan(&remaining, &boundary))
	require.Equal(t, 1, remaining)
	require.Zero(t, boundary)
	require.Equal(t, before, f.estimate(t))
	_, err = f.db.Exec(`DROP TRIGGER reject_archive ON openai_consumption_invocations; DROP FUNCTION reject_archive()`)
	require.NoError(t, err)
	count, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, true)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.Equal(t, before, f.estimate(t))
}

func TestOpenAIConsumptionArchiveRechecksAfterMemberLock(t *testing.T) {
	for _, change := range []string{"冻结用量到达", "完成时间推进", "明细入账时间推进"} {
		t.Run(change, func(t *testing.T) {
			f := newQuotaArchiveFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			invocations := change != "明细入账时间推进"
			if invocations {
				require.NoError(t, f.repo.BeginOpenAIConsumption(ctx, "recheck", 3, f.member, "main", f.at.Add(-time.Minute)))
				require.NoError(t, f.repo.FinishOpenAIConsumption(ctx, "recheck", "main", "settled", f.at, nil))
			} else {
				_, err := f.db.ExecContext(ctx, `UPDATE openai_consumption SET recorded_at=$1 WHERE request_id='baseline-0'`, f.at)
				require.NoError(t, err)
			}
			blocker, err := f.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = blocker.Rollback() }()
			require.NoError(t, lockOpenAIConsumptionMember(ctx, blocker, f.member))
			var blockerPID int
			require.NoError(t, blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID))
			type outcome struct {
				count int64
				err   error
			}
			done := make(chan outcome, 1)
			go func() {
				count, err := archiveOpenAIConsumptionBatch(ctx, f.db, invocations)
				done <- outcome{count, err}
			}()
			require.Eventually(t, func() bool {
				var blocked bool
				err := f.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, blockerPID).Scan(&blocked)
				return err == nil && blocked
			}, 5*time.Second, 10*time.Millisecond, "候选读取后应先等待成员锁，不能先占住调用行")
			switch change {
			case "冻结用量到达":
				entry := consumptionCommand("recheck").OpenAIConsumption
				entry.InvocationID, entry.MemberIdentity = "recheck", f.member
				entry.PricingAt, entry.CompletedAt = f.at.Add(-time.Minute), f.at
				data, err := json.Marshal(entry)
				require.NoError(t, err)
				_, err = blocker.ExecContext(ctx, `UPDATE openai_consumption_invocations SET status='awaiting',finished_at=$1,consumption=$2 WHERE id='recheck'`, f.at, string(data))
				require.NoError(t, err)
			case "完成时间推进":
				_, err := blocker.ExecContext(ctx, `UPDATE openai_consumption_invocations SET status='unmetered',finished_at=now() WHERE id='recheck'`)
				require.NoError(t, err)
			case "明细入账时间推进":
				_, err := blocker.ExecContext(ctx, `UPDATE openai_consumption SET recorded_at=now() WHERE request_id='baseline-0'`)
				require.NoError(t, err)
			}
			require.NoError(t, blocker.Commit())
			select {
			case result := <-done:
				require.NoError(t, result.err)
				require.Zero(t, result.count, "取锁后必须重新检查状态及保留期")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var boundary, pending int64
			var verified bool
			require.NoError(t, f.db.QueryRowContext(ctx, `SELECT SUM((reading->>'boundary')::bigint),SUM((reading->>'pending')::bigint),bool_and((reading->>'verified')::boolean)
			 FROM openai_quota_observations WHERE window_kind='7d'`).Scan(&boundary, &pending, &verified))
			require.Zero(t, boundary)
			require.Zero(t, pending)
			require.True(t, verified)
		})
	}
}

func TestOpenAIConsumptionArchiveConcurrentAndBounded(t *testing.T) {
	t.Run("并发归档只累加一次", func(t *testing.T) {
		f := newQuotaArchiveFixture(t)
		require.NoError(t, f.repo.BeginOpenAIConsumption(t.Context(), "concurrent", 3, f.member, "main", f.at.Add(-time.Minute)))
		require.NoError(t, f.repo.FinishOpenAIConsumption(t.Context(), "concurrent", "main", "settled", f.at.Add(121*time.Minute), nil))
		var wg sync.WaitGroup
		errors := make(chan error, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, true)
				errors <- err
			}()
		}
		wg.Wait()
		close(errors)
		for err := range errors {
			require.NoError(t, err)
		}
		var boundary int64
		require.NoError(t, f.db.QueryRow(`SELECT SUM((reading->>'boundary')::bigint) FROM openai_quota_observations WHERE window_kind='7d'`).Scan(&boundary))
		require.Equal(t, int64(3), boundary)
	})
	t.Run("单批最多一千条", func(t *testing.T) {
		db := consumptionTestDB(t)
		_, err := db.Exec(`INSERT INTO openai_consumption_invocations(id,account_id,member_identity,pool,started_at,finished_at,status)
		 SELECT 'bounded-'||n,3,'member','main',now()-interval '91 days',now()-interval '91 days','ignored' FROM generate_series(1,1001) n`)
		require.NoError(t, err)
		for _, want := range []int64{1000, 1, 0} {
			count, err := archiveOpenAIConsumptionBatch(t.Context(), db, true)
			require.NoError(t, err)
			require.Equal(t, want, count)
		}
	})
}

func TestOpenAIConsumptionArchiveHistoricalPeriodFallback(t *testing.T) {
	for _, quality := range []string{"完整周期", "跨边界", "缺少用量", "无法确定终态"} {
		t.Run(quality, func(t *testing.T) {
			f := newQuotaArchiveFixture(t)
			if quality != "完整周期" {
				require.NoError(t, f.repo.BeginOpenAIConsumption(t.Context(), "historical-quality", 3, f.member, "main", f.at.Add(-time.Minute)))
				switch quality {
				case "跨边界":
					require.NoError(t, f.repo.FinishOpenAIConsumption(t.Context(), "historical-quality", "main", "settled", f.at.Add(121*time.Minute), nil))
				case "缺少用量":
					require.NoError(t, f.repo.FinishOpenAIConsumption(t.Context(), "historical-quality", "main", "unmetered", f.at.Add(30*time.Minute), nil))
				}
			}
			_, err := f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1`, f.at)
			require.NoError(t, err)
			require.NoError(t, pruneOpenAIConsumption(t.Context(), f.db))
			var details, invocations int
			require.NoError(t, f.db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption),(SELECT count(*) FROM openai_consumption_invocations)`).Scan(&details, &invocations))
			require.Zero(t, details)
			if quality == "无法确定终态" {
				require.Equal(t, 1, invocations)
			} else {
				require.Zero(t, invocations)
			}

			now := time.Now().UTC().Truncate(time.Second)
			idle, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", now)
			require.NoError(t, err)
			require.NotNil(t, idle["7d"], "空闲数月也应读取最近一个历史周期")
			require.Equal(t, "observation_stale", idle["7d"].Reason)
			if quality == "跨边界" || quality == "无法确定终态" {
				require.False(t, idle["7d"].Historical)
				require.Nil(t, idle["7d"].TotalUSD, "历史样本全部缺少可靠边界金额时不产生容量")
			} else {
				require.True(t, idle["7d"].Historical)
				require.NotNil(t, idle["7d"].TotalUSD)
				require.InDelta(t, 50, *idle["7d"].TotalUSD, 1e-10)
			}
			// 新周期仅有一个可靠样本，从可比历史中读取容量及原始样本跨度。
			at, reset := now.Add(-time.Hour), now.Add(5*24*time.Hour)
			insertQuotaTestObservation(t, f.db, f.account, at, reset, 604800, 40)
			got, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", at.Add(time.Second))
			require.NoError(t, err)
			if quality == "无法确定终态" {
				require.False(t, got["7d"].Historical)
				require.Equal(t, "pending_usage", got["7d"].Reason)
				require.Nil(t, got["7d"].TotalUSD)
				return
			}
			if quality == "跨边界" {
				require.False(t, got["7d"].Historical)
				require.Nil(t, got["7d"].TotalUSD)
			} else {
				require.True(t, got["7d"].Historical)
				require.NotNil(t, got["7d"].TotalUSD)
				require.Equal(t, idle["7d"].TotalUSD, got["7d"].TotalUSD)
				require.Equal(t, idle["7d"].SampleTo, got["7d"].SampleTo)
			}
			require.Zero(t, got["7d"].WindowCostUSD)
			// 新周期两次正增量直接生成容量，不因另一模型重新等待样本。
			cmd := consumptionCommand("current-other-model")
			cmd.BalanceCost = 0
			entry := cmd.OpenAIConsumption
			entry.MemberIdentity, entry.CostUSD = f.member, 4
			entry.PricingAt, entry.CompletedAt = at.Add(time.Minute), at.Add(2*time.Minute)
			entry.Parts[0].Model, entry.Parts[0].Price.Model, entry.Parts[0].CostUSD = "other-model", "other-model", 4
			_, err = NewUsageBillingRepository(nil, f.db).Apply(t.Context(), cmd)
			require.NoError(t, err)
			insertQuotaTestObservation(t, f.db, f.account, at.Add(10*time.Minute), reset, 604800, 48)
			got, err = f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", at.Add(10*time.Minute+time.Second))
			require.NoError(t, err)
			require.NotNil(t, got["7d"].TotalUSD)
			require.Equal(t, "ready", got["7d"].Status)
			require.Equal(t, 2, got["7d"].Samples)
			require.InDelta(t, 50, *got["7d"].TotalUSD, 1e-10)
			require.False(t, got["7d"].Historical)
		})
	}
}

func TestOpenAIConsumptionArchiveHistoricalSelectionBound(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	_, err := f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1`, f.at)
	require.NoError(t, err)
	require.NoError(t, pruneOpenAIConsumption(t.Context(), f.db))
	now := time.Now().UTC().Truncate(time.Second)
	// 更近的旧周期只有一个观测，查询不能继续扫更早的完整周期找可用估计。
	newer := now.Add(-45 * 24 * time.Hour)
	insertQuotaTestObservation(t, f.db, f.account, newer, newer.Add(5*24*time.Hour), 604800, 40)
	got, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", now)
	require.NoError(t, err)
	require.Nil(t, got["7d"].TotalUSD)
	require.Equal(t, 1, got["7d"].Samples)
	require.Equal(t, newer.Add(time.Second), *got["7d"].UpdatedAt)
	// 主池、Spark 的历史锚点分别查询。
	spark, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "spark", now)
	require.NoError(t, err)
	require.Empty(t, spark)
}

func TestOpenAIConsumptionArchiveMissingUsageLifetime(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	old := time.Now().UTC().Truncate(time.Second).Add(-91 * 24 * time.Hour)
	for _, status := range []string{"unmetered", "ignored"} {
		require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), status, 3, "member", "all", old.Add(-time.Minute)))
		for range 2 {
			require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), status, "all", status, old, nil))
		}
	}
	before, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), before.Requests)
	require.Equal(t, int64(1), before.IncompleteRequests)
	require.Zero(t, before.CostUSD)
	var pool, status string
	var noParts bool
	var details, observations, prices, claims int
	var balance float64
	require.NoError(t, db.QueryRow(`SELECT pool,valuation->>'status',valuation->'parts'='[]'::jsonb FROM openai_consumption_daily`).Scan(&pool, &status, &noParts))
	require.Equal(t, "all", pool)
	require.Equal(t, "usage_missing", status)
	require.True(t, noParts)
	require.NoError(t, pruneOpenAIConsumption(t.Context(), db))
	var invocations int
	require.NoError(t, db.QueryRow(`SELECT (SELECT count(*) FROM openai_consumption_invocations),(SELECT count(*) FROM openai_consumption),
	 (SELECT count(*) FROM openai_quota_observations),(SELECT count(*) FROM openai_consumption_prices),(SELECT count(*) FROM openai_consumption_claims),
	 (SELECT balance FROM users WHERE id=1)`).Scan(&invocations, &details, &observations, &prices, &claims, &balance))
	require.Zero(t, invocations)
	require.Zero(t, details)
	require.Zero(t, observations, "失败期间没有 WHAM 观测也须保留长期缺口")
	require.Zero(t, prices)
	require.Zero(t, claims)
	require.Equal(t, 100.0, balance)
	// 已归档调用的迟到 finish 也不能凭调用 ID 再次累计。
	require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), "unmetered", "all", "unmetered", old, nil))
	after, err := (&usageLogRepository{sql: db}).GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestOpenAIConsumptionArchiveMissingUsageTransitionAtomic(t *testing.T) {
	db := consumptionTestDB(t)
	repo := &usageLogRepository{sql: db}
	at := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, repo.BeginOpenAIConsumption(t.Context(), "atomic-missing", 3, "member", "all", at.Add(-time.Minute)))
	_, err := db.Exec(`CREATE FUNCTION reject_missing_usage() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'missing usage offline'; END $$;
	 CREATE TRIGGER reject_missing_usage BEFORE INSERT ON openai_consumption_daily FOR EACH ROW EXECUTE FUNCTION reject_missing_usage()`)
	require.NoError(t, err)
	err = repo.FinishOpenAIConsumption(t.Context(), "atomic-missing", "all", "unmetered", at, nil)
	require.ErrorContains(t, err, "missing usage offline")
	var status string
	var unfinished bool
	require.NoError(t, db.QueryRow(`SELECT status,finished_at IS NULL FROM openai_consumption_invocations WHERE id='atomic-missing'`).Scan(&status, &unfinished))
	require.Equal(t, "pending", status)
	require.True(t, unfinished)
	stats, err := repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Zero(t, stats.Requests)
	_, err = db.Exec(`DROP TRIGGER reject_missing_usage ON openai_consumption_daily; DROP FUNCTION reject_missing_usage()`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, repo.FinishOpenAIConsumption(t.Context(), "atomic-missing", "all", "unmetered", at, nil))
	}
	stats, err = repo.GetOpenAIConsumptionStats(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, int64(1), stats.Requests)
	require.Equal(t, int64(1), stats.IncompleteRequests)
	require.Zero(t, stats.CostUSD)
}
