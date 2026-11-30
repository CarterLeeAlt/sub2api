//go:build unit

package repository

import (
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func (f *quotaArchiveFixture) observations(t *testing.T) []service.OpenAIQuotaObservation {
	t.Helper()
	groups, err := f.repo.getOpenAIQuotaObservations(t.Context(), f.member, "main", f.at.Add(2*time.Hour+time.Second))
	require.NoError(t, err)
	readings := groups["7d"]
	sort.Slice(readings, func(i, j int) bool { return readings[i].QueryStarted.Before(readings[j].QueryStarted) })
	require.Len(t, readings, 3)
	return readings
}

func (f *quotaArchiveFixture) recordBoundary(t *testing.T, id, pool, status, link string, cost float64, start, finish time.Time) {
	t.Helper()
	cmd := consumptionCommand(id)
	cmd.BalanceCost = 0
	entry := cmd.OpenAIConsumption
	entry.MemberIdentity, entry.Pool, entry.Status = f.member, pool, status
	entry.PricingAt, entry.CompletedAt = start, finish
	entry.CostUSD, entry.Parts[0].CostUSD = cost, cost
	if link != "none" {
		entry.InvocationID = id
	}
	if link == "tracked" {
		require.NoError(t, f.repo.BeginOpenAIConsumption(t.Context(), id, 3, f.member, pool, start))
	}
	_, err := NewUsageBillingRepository(nil, f.db).Apply(t.Context(), cmd)
	require.NoError(t, err)
}

func TestOpenAIQuotaObservationPendingClosedEndpoints(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	reading := f.observations(t)[2]
	for _, tc := range []struct {
		name, status string
		start        time.Time
		finish       any
		want         int64
	}{
		{"finish_before_period", "awaiting", reading.PeriodStart.Add(-time.Hour), reading.PeriodStart.Add(-time.Microsecond), 0},
		{"finish_at_period", "awaiting", reading.PeriodStart.Add(-time.Hour), reading.PeriodStart, 1},
		{"finish_after_period", "awaiting", reading.PeriodStart.Add(-time.Hour), reading.PeriodStart.Add(time.Microsecond), 1},
		{"start_at_query_end", "pending", reading.QueryEnded, nil, 1},
		{"start_after_query_end", "pending", reading.QueryEnded.Add(time.Microsecond), nil, 0},
		{"long_pending", "pending", reading.PeriodStart.Add(-100 * 24 * time.Hour), nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := f.observations(t)[2].Pending
			_, err := f.db.Exec(`INSERT INTO openai_consumption_invocations(id,account_id,member_identity,pool,started_at,finished_at,status)
			 VALUES($1,3,$2,'main',$3,$4,$5)`, tc.name, f.member, tc.start, tc.finish, tc.status)
			require.NoError(t, err)
			got := f.observations(t)[2]
			require.Equal(t, before+tc.want, got.Pending)
			require.Zero(t, got.Boundary)
			require.Zero(t, got.BoundaryCostUSD)
			require.False(t, got.BoundaryCostUnknown)
		})
	}
}

func TestOpenAIQuotaObservationBoundaryCostsAndClosedEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name, pool, status, link string
		cost                     float64
		start, finish            time.Duration
		wantBoundary             int64
		wantUnknown              bool
	}{
		{"finished_before_query", "main", "complete", "tracked", 100, -time.Minute, -time.Microsecond, 0, false},
		{"finished_at_query", "main", "complete", "tracked", 7, -time.Minute, 0, 1, false},
		{"started_at_query_end", "main", "complete", "tracked", 9, time.Second, time.Minute, 1, false},
		{"started_after_query_end", "main", "complete", "tracked", 100, time.Second + time.Microsecond, time.Minute, 0, false},
		{"small_cost", "main", "complete", "tracked", .00000001, -time.Minute, time.Minute, 1, false},
		{"large_cost", "main", "complete", "tracked", 123456.78, -time.Minute, time.Minute, 1, false},
		{"zero_is_known", "main", "complete", "tracked", 0, -time.Minute, time.Minute, 1, false},
		{"partial_amount", "main", "incomplete", "tracked", 7, -time.Minute, time.Minute, 1, true},
		{"unpriced_zero", "main", "incomplete", "tracked", 0, -time.Minute, time.Minute, 1, true},
		{"untracked_detail", "main", "complete", "none", 7, -time.Minute, time.Minute, 1, false},
		{"archived_invocation_residual_detail", "main", "complete", "orphan", 7, -time.Minute, time.Minute, 0, false},
		{"spark_isolated", "spark", "complete", "tracked", 7, -time.Minute, time.Minute, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaArchiveFixture(t)
			query := f.at.Add(2 * time.Hour)
			f.recordBoundary(t, tc.name, tc.pool, tc.status, tc.link, tc.cost, query.Add(tc.start), query.Add(tc.finish))
			got := f.observations(t)[2]
			require.Equal(t, tc.wantBoundary, got.Boundary)
			wantCost := 0.0
			if tc.wantBoundary != 0 {
				wantCost = tc.cost
			}
			require.InDelta(t, wantCost, got.BoundaryCostUSD, 1e-9)
			require.Equal(t, tc.wantUnknown, got.BoundaryCostUnknown)
			require.Zero(t, got.Pending)
		})
	}
}

func TestOpenAIQuotaObservationUnknownBoundaryAndLegacyArchive(t *testing.T) {
	for _, tc := range []struct {
		name, status, pool string
		archived           string
		wantBoundary       int64
		wantUnknown        bool
	}{
		{"missing_ledger", "settled", "main", `{}`, 1, true},
		{"unmetered", "unmetered", "all", `{}`, 1, true},
		{"legacy_without_boundary", "", "", `{"boundary":0}`, 0, false},
		{"legacy_unknown_boundary", "", "", `{"boundary":2}`, 2, true},
		{"known_zero_archive", "", "", `{"boundary":2,"boundary_cost_usd":0,"boundary_cost_unknown":false}`, 2, false},
		{"sticky_unknown_archive", "", "", `{"boundary":2,"boundary_cost_usd":5,"boundary_cost_unknown":true}`, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQuotaArchiveFixture(t)
			_, err := f.db.Exec(`UPDATE openai_quota_observations SET reading=(reading-'boundary_cost_usd'-'boundary_cost_unknown') || $1::jsonb`, tc.archived)
			require.NoError(t, err)
			if tc.status != "" {
				require.NoError(t, f.repo.BeginOpenAIConsumption(t.Context(), tc.name, 3, f.member, tc.pool, f.at.Add(-time.Minute)))
				require.NoError(t, f.repo.FinishOpenAIConsumption(t.Context(), tc.name, tc.pool, tc.status, f.at.Add(121*time.Minute), nil))
			}
			before := f.observations(t)[2]
			require.Equal(t, tc.wantBoundary, before.Boundary)
			require.Equal(t, tc.wantUnknown, before.BoundaryCostUnknown)
			f.recordBoundary(t, "live", "main", "complete", "tracked", 3, f.at.Add(-time.Minute), f.at.Add(121*time.Minute))
			got := f.observations(t)[2]
			require.Equal(t, before.Boundary+1, got.Boundary)
			require.InDelta(t, before.BoundaryCostUSD+3, got.BoundaryCostUSD, 1e-10)
			require.Equal(t, tc.wantUnknown, got.BoundaryCostUnknown, "已归档未知状态不能被完整实时金额覆盖")
			beforeArchive := f.observations(t)
			_, err = archiveOpenAIConsumptionBatch(t.Context(), f.db, true)
			require.NoError(t, err)
			require.Equal(t, beforeArchive, f.observations(t))
		})
	}
}

func TestOpenAIQuotaObservationBoundaryPrefixMatchesIntervals(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	type interval struct {
		start, finish time.Time
		cost          float64
		unknown       bool
	}
	var intervals []interval
	for i, endpoints := range [][2]time.Duration{
		{-time.Hour, -time.Minute}, {-time.Hour, 0}, {-time.Minute, 121 * time.Minute},
		{time.Second, time.Minute}, {time.Minute, time.Hour}, {time.Hour, time.Hour},
		{time.Hour + time.Second, 2 * time.Hour}, {119 * time.Minute, 2*time.Hour + time.Second},
		{2*time.Hour + time.Second, 3 * time.Hour}, {2*time.Hour + 2*time.Second, 3 * time.Hour},
	} {
		item := interval{f.at.Add(endpoints[0]), f.at.Add(endpoints[1]), float64(i) / 100, i%3 == 0}
		status := "complete"
		if item.unknown {
			status = "incomplete"
		}
		f.recordBoundary(t, fmt.Sprintf("interval-%d", i), "main", status, "tracked", item.cost, item.start, item.finish)
		intervals = append(intervals, item)
	}
	for _, reading := range f.observations(t) {
		var count int64
		var cost float64
		var unknown bool
		for _, item := range intervals {
			if !item.start.After(reading.QueryEnded) && !item.finish.Before(reading.QueryStarted) {
				count++
				cost += item.cost
				unknown = unknown || item.unknown
			}
		}
		require.Equal(t, count, reading.Boundary)
		require.InDelta(t, cost, reading.BoundaryCostUSD, 1e-10)
		require.Equal(t, unknown, reading.BoundaryCostUnknown)
	}
}

func TestOpenAIQuotaObservationFrozenAmountIsNotLedgerEvidence(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	entry := consumptionCommand("not-booked").OpenAIConsumption
	entry.MemberIdentity, entry.InvocationID = f.member, "not-booked"
	entry.PricingAt, entry.CompletedAt = f.at.Add(-time.Minute), f.at.Add(121*time.Minute)
	require.NoError(t, f.repo.BeginOpenAIConsumption(t.Context(), entry.InvocationID, 3, f.member, "main", entry.PricingAt))
	require.NoError(t, f.repo.FinishOpenAIConsumption(t.Context(), entry.InvocationID, "main", "settled", entry.CompletedAt, entry))
	for _, reading := range f.observations(t) {
		require.Equal(t, int64(1), reading.Boundary)
		require.Zero(t, reading.BoundaryCostUSD)
		require.True(t, reading.BoundaryCostUnknown)
	}
}

func TestOpenAIQuotaObservationBoundaryTinyCostAfterLargePrefix(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	f.recordBoundary(t, "large-completed", "main", "complete", "tracked", 1e12, f.at.Add(time.Minute), f.at.Add(2*time.Minute))
	f.recordBoundary(t, "tiny-boundary", "main", "complete", "tracked", 1e-8, f.at.Add(119*time.Minute), f.at.Add(121*time.Minute))
	readings := f.observations(t)
	require.Zero(t, readings[1].BoundaryCostUSD)
	require.Equal(t, 1e-8, readings[2].BoundaryCostUSD, "账本最小精度的金额不应被大额前缀相减抹去")
	require.False(t, readings[2].BoundaryCostUnknown)
}

func TestOpenAIConsumptionArchiveBoundaryBatchAndLiveMix(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	// 1001 个关联请求跨过所有观测，使两个表的分批边界落在不同请求上。
	_, err := f.db.Exec(`INSERT INTO openai_consumption_invocations(id,account_id,member_identity,pool,started_at,finished_at,status)
	 SELECT 'batch-'||lpad(n::text,4,'0'),3,$1,'main',$2::timestamptz-interval '1 minute',$2::timestamptz+interval '121 minutes','settled'
	 FROM generate_series(1,1001) n`, f.member, f.at)
	require.NoError(t, err)
	_, err = f.db.Exec(`INSERT INTO openai_consumption(request_id,api_key_id,account_id,member_identity,pool,completed_at,recorded_at,status,cost_usd,detail,invocation_id)
	 SELECT id,2,3,member_identity,pool,finished_at,started_at,'complete',1,jsonb_build_object('pricing_at',started_at,'parts','[]'::jsonb),id
	 FROM openai_consumption_invocations`)
	require.NoError(t, err)
	f.recordBoundary(t, "fresh-live", "main", "incomplete", "none", .5, f.at.Add(-time.Minute), f.at.Add(121*time.Minute))
	before := f.observations(t)
	for _, reading := range before {
		require.Equal(t, int64(1002), reading.Boundary)
		require.InDelta(t, 1001.5, reading.BoundaryCostUSD, 1e-10)
		require.True(t, reading.BoundaryCostUnknown)
	}
	for _, stage := range []struct {
		invocations bool
		want        int64
	}{{false, 1000}, {true, 1000}, {true, 1}, {false, 1}, {false, 0}, {true, 0}} {
		count, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, stage.invocations)
		require.NoError(t, err)
		require.Equal(t, stage.want, count)
		require.Equal(t, before, f.observations(t))
	}
}

func TestOpenAIConsumptionArchiveBoundaryTransferRollback(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	f.recordBoundary(t, "transfer-rollback", "main", "complete", "tracked", 5, f.at.Add(-time.Minute), f.at.Add(121*time.Minute))
	_, err := f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1 WHERE request_id='transfer-rollback'`, f.at)
	require.NoError(t, err)
	before := f.observations(t)
	_, err = f.db.Exec(`CREATE FUNCTION reject_detail_archive() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'detail archive rejected'; END $$;
	 CREATE TRIGGER reject_detail_archive BEFORE DELETE ON openai_consumption FOR EACH ROW EXECUTE FUNCTION reject_detail_archive()`)
	require.NoError(t, err)
	_, err = archiveOpenAIConsumptionBatch(t.Context(), f.db, false)
	require.ErrorContains(t, err, "detail archive rejected")
	var transferred bool
	require.NoError(t, f.db.QueryRow(`SELECT COALESCE(consumption ? 'quota_boundary_cost_usd',FALSE) FROM openai_consumption_invocations WHERE id='transfer-rollback'`).Scan(&transferred))
	require.False(t, transferred)
	require.Equal(t, before, f.observations(t))
}

func TestOpenAIConsumptionArchiveBoundaryConcurrentStages(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	f.recordBoundary(t, "concurrent-stages", "main", "complete", "tracked", 4, f.at.Add(-time.Minute), f.at.Add(121*time.Minute))
	_, err := f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1 WHERE request_id='concurrent-stages'`, f.at)
	require.NoError(t, err)
	before := f.observations(t)
	var wg sync.WaitGroup
	errors := make(chan error, 4)
	for _, invocations := range []bool{true, false, false, true} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, invocations)
			errors <- err
		}()
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	require.Equal(t, before, f.observations(t))
	var cost float64
	var count int64
	require.NoError(t, f.db.QueryRow(`SELECT SUM((reading->>'boundary')::bigint),SUM((reading->>'boundary_cost_usd')::numeric)
	 FROM openai_quota_observations WHERE window_kind='7d'`).Scan(&count, &cost))
	require.Equal(t, int64(3), count)
	require.Equal(t, 12.0, cost)
}

func TestOpenAIConsumptionArchiveBoundaryCostsTwoStages(t *testing.T) {
	for _, link := range []string{"tracked", "none"} {
		for _, invocationFirst := range []bool{false, true} {
			for _, status := range []string{"complete", "incomplete"} {
				t.Run(fmt.Sprintf("%s/invocation_first_%t/%s", link, invocationFirst, status), func(t *testing.T) {
					f := newQuotaArchiveFixture(t)
					f.recordBoundary(t, "archived", "main", status, link, 2.5, f.at.Add(-time.Minute), f.at.Add(121*time.Minute))
					_, err := f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1 WHERE request_id='archived'`, f.at)
					require.NoError(t, err)
					before := f.observations(t)
					for _, stage := range []bool{invocationFirst, invocationFirst, !invocationFirst, !invocationFirst} {
						_, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, stage)
						require.NoError(t, err)
						require.Equal(t, before, f.observations(t), "中间阶段和重试不得漏计或重复计算")
					}
					var count int64
					var cost float64
					var unknown bool
					require.NoError(t, f.db.QueryRow(`SELECT SUM((reading->>'boundary')::bigint),SUM((reading->>'boundary_cost_usd')::numeric),
					 bool_or((reading->>'boundary_cost_unknown')::boolean) FROM openai_quota_observations WHERE window_kind='7d'`).Scan(&count, &cost, &unknown))
					require.Equal(t, int64(3), count)
					require.InDelta(t, 7.5, cost, 1e-10)
					require.Equal(t, status != "complete", unknown)
					insertQuotaTestObservation(t, f.db, f.account, f.at.Add(2*time.Hour), f.at.Add(5*24*time.Hour), 604800, 60)
					require.Equal(t, before, f.observations(t), "归档衍生字段不应触发同代冲突")
				})
			}
		}
	}
}

func TestOpenAIConsumptionArchiveLegacyUnknownStaysSticky(t *testing.T) {
	for _, link := range []string{"tracked", "none"} {
		t.Run(link, func(t *testing.T) {
			f := newQuotaArchiveFixture(t)
			_, err := f.db.Exec(`UPDATE openai_quota_observations SET reading=(reading-'boundary_cost_usd'-'boundary_cost_unknown') || '{"boundary":1}'::jsonb`)
			require.NoError(t, err)
			f.recordBoundary(t, "partial-archive", "main", "complete", link, 0, f.at.Add(-time.Minute), f.at.Add(121*time.Minute))
			_, err = f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1`, f.at)
			require.NoError(t, err)
			before := f.observations(t)
			require.NoError(t, pruneOpenAIConsumption(t.Context(), f.db))
			require.Equal(t, before, f.observations(t))
			for _, reading := range f.observations(t) {
				require.Equal(t, int64(2), reading.Boundary)
				require.Zero(t, reading.BoundaryCostUSD)
				require.True(t, reading.BoundaryCostUnknown)
			}
			var data []byte
			require.NoError(t, f.db.QueryRow(`SELECT reading FROM openai_quota_observations LIMIT 1`).Scan(&data))
			var persisted map[string]any
			require.NoError(t, json.Unmarshal(data, &persisted))
			require.Equal(t, true, persisted["boundary_cost_unknown"])
			require.Equal(t, 0.0, persisted["boundary_cost_usd"])
		})
	}
}

func TestOpenAIConsumptionArchiveLegacyInvocationResidualDetailNoDoubleCount(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	// 模拟旧版归档：invocation 行已被删除并将 boundary=1 写入观测，但关联的 openai_consumption 明细尚未删除且无标记。
	_, err := f.db.Exec(`UPDATE openai_quota_observations SET reading=(reading-'boundary_cost_usd'-'boundary_cost_unknown') || '{"boundary":1}'::jsonb`)
	require.NoError(t, err)
	f.recordBoundary(t, "legacy-archived-inv", "main", "complete", "orphan", 2.5, f.at.Add(-time.Minute), f.at.Add(121*time.Minute))
	_, err = f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1 WHERE request_id='legacy-archived-inv'`, f.at)
	require.NoError(t, err)

	before := f.observations(t)
	for _, reading := range before {
		require.Equal(t, int64(1), reading.Boundary, "关联明细在 invocation 已归档后不得在实时读取时重复计入边界")
		require.Zero(t, reading.BoundaryCostUSD)
		require.True(t, reading.BoundaryCostUnknown)
	}

	require.NoError(t, pruneOpenAIConsumption(t.Context(), f.db))
	after := f.observations(t)
	require.Equal(t, before, after, "归档清理旧版残留关联明细时不得重复累计 boundary 或叠加金额")

	var remaining int64
	require.NoError(t, f.db.QueryRow(`SELECT COUNT(*) FROM openai_consumption WHERE request_id='legacy-archived-inv'`).Scan(&remaining))
	require.Zero(t, remaining)
}

func TestOpenAIQuotaObservationSubMicrosecondMatchesArchive(t *testing.T) {
	for _, link := range []string{"tracked", "none"} {
		t.Run(link, func(t *testing.T) {
			f := newQuotaArchiveFixture(t)
			// 写入一条带 400ns 亚微秒偏移的观测：PostgreSQL timestamptz 列按微秒存储，
			// 实时读取与归档 SQL 必须使用同一微秒口径判定边界。
			atNano := f.at.Add(3*time.Hour + 400*time.Nanosecond)
			insertQuotaTestObservation(t, f.db, f.account, atNano, f.at.Add(5*24*time.Hour), 604800, 70)
			// 调用/明细的完成时间落在该观测 PostgreSQL 微秒列同一微秒（早 400ns）。
			f.recordBoundary(t, "sub-us-finish", "main", "incomplete", link, 1.5, f.at.Add(3*time.Hour-time.Minute), f.at.Add(3*time.Hour))
			// 另加一条在观测结束微秒后 400ns 启动的独立明细（同样落入同一数据库微秒）。
			f.recordBoundary(t, "sub-us-start", "main", "complete", link, 2.0, f.at.Add(3*time.Hour+time.Second+400*time.Nanosecond), f.at.Add(3*time.Hour+2*time.Minute))
			_, err := f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1 WHERE request_id IN ('sub-us-finish','sub-us-start')`, f.at)
			require.NoError(t, err)

			readAll := func() []service.OpenAIQuotaObservation {
				groups, err := f.repo.getOpenAIQuotaObservations(t.Context(), f.member, "main", f.at.Add(3*time.Hour+2*time.Second))
				require.NoError(t, err)
				readings := groups["7d"]
				sort.Slice(readings, func(i, j int) bool { return readings[i].QueryStarted.Before(readings[j].QueryStarted) })
				require.Len(t, readings, 4)
				return readings
			}

			before := readAll()
			beforeEst, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", f.at.Add(3*time.Hour+2*time.Second))
			require.NoError(t, err)
			require.Equal(t, int64(2), before[3].Boundary, "同一数据库微秒的完成/启动边界在归档前即应与归档 SQL 一致")
			require.InDelta(t, 3.5, before[3].BoundaryCostUSD, 1e-10)
			require.True(t, before[3].BoundaryCostUnknown)

			require.NoError(t, pruneOpenAIConsumption(t.Context(), f.db))
			after := readAll()
			afterEst, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", f.at.Add(3*time.Hour+2*time.Second))
			require.NoError(t, err)
			require.Equal(t, before, after, "亚微秒观测在归档前后边界计数、金额和未知标记必须完全一致")
			require.Equal(t, beforeEst["7d"], afterEst["7d"], "归档前后估算结果不得跳变")
		})
	}
}

func TestOpenAIConsumptionArchivePartialDecimalBoundaryExact(t *testing.T) {
	f := newQuotaArchiveFixture(t)
	// 0.1 + 0.2 在 float64 分别相加时为 0.30000000000000004；
	// 已归档金额与实时金额必须在十进制层合并后再统一转 float64，避免部分归档导致上限跳动。
	f.recordBoundary(t, "dec-archived", "main", "complete", "none", .1, f.at.Add(-time.Minute), f.at.Add(121*time.Minute))
	f.recordBoundary(t, "dec-live", "main", "complete", "none", .2, f.at.Add(-time.Minute), f.at.Add(121*time.Minute))
	_, err := f.db.Exec(`UPDATE openai_consumption SET recorded_at=$1 WHERE request_id='dec-archived'`, f.at)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE openai_consumption SET recorded_at=now(),completed_at=now() WHERE request_id='dec-live'`)
	require.NoError(t, err)

	before := f.observations(t)
	require.Equal(t, 0.3, before[2].BoundaryCostUSD)

	count, err := archiveOpenAIConsumptionBatch(t.Context(), f.db, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)

	partial := f.observations(t)
	require.Equal(t, before, partial, "部分归档后的边界费用必须与全实时比特级一致")
	require.Equal(t, 0.3, partial[2].BoundaryCostUSD)
}

func TestOpenAIQuotaObservationContinuousBoundaryAcrossCycles(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(fmt.Sprintf("historical_archived_%t", archived), func(t *testing.T) {
			db := consumptionTestDB(t)
			f := &quotaArchiveFixture{db: db, repo: &usageLogRepository{sql: db}, at: time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)}
			f.account = &service.Account{ID: 3, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
				Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
			f.member = service.OpenAIConsumptionIdentity(f.account)
			old := f.at.Add(-91 * 24 * time.Hour)
			oldReset, currentReset := old.Add(5*24*time.Hour), f.at.Add(5*24*time.Hour)
			f.recordBoundary(t, "old-boundary", "main", "complete", "tracked", .1, old.Add(-time.Minute), old.Add(61*time.Minute))
			f.recordBoundary(t, "old-growth", "main", "complete", "tracked", 72.336, old.Add(10*time.Minute), old.Add(11*time.Minute))
			insertQuotaTestObservation(t, db, f.account, old, oldReset, 604800, 40)
			insertQuotaTestObservation(t, db, f.account, old.Add(time.Hour), oldReset, 604800, 50)
			previous, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", old.Add(time.Hour+time.Second))
			require.NoError(t, err)
			require.Equal(t, "ready", previous["7d"].Status)
			require.NotNil(t, previous["7d"].TotalUSD)
			require.InDelta(t, 723.36, *previous["7d"].TotalUSD, 1e-9)
			if archived {
				_, err := db.Exec(`UPDATE openai_consumption SET recorded_at=$1`, old)
				require.NoError(t, err)
				require.NoError(t, pruneOpenAIConsumption(t.Context(), db))
			}

			// 所有新周期观测均与同一个已终结且已入账的请求重叠。
			f.recordBoundary(t, "current-boundary", "main", "complete", "tracked", .1, f.at.Add(-time.Minute), f.at.Add(6*time.Minute))
			insertQuotaTestObservation(t, db, f.account, f.at, currentReset, 604800, 45)
			initial, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", f.at.Add(time.Second))
			require.NoError(t, err)
			require.True(t, initial["7d"].Historical)
			require.InDelta(t, 723.36, *initial["7d"].TotalUSD, 1e-9)

			f.recordBoundary(t, "current-growth", "main", "complete", "tracked", .68, f.at.Add(time.Minute), f.at.Add(90*time.Second))
			insertQuotaTestObservation(t, db, f.account, f.at.Add(2*time.Minute), currentReset, 604800, 46)
			ready, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", f.at.Add(2*time.Minute+time.Second))
			require.NoError(t, err)
			estimate := ready["7d"]
			require.Equal(t, "ready", estimate.Status)
			require.Equal(t, "low_percent_delta", estimate.Reason)
			require.False(t, estimate.Historical)
			require.InDelta(t, 68, *estimate.TotalUSD, 1e-9)
			require.InDelta(t, 29, *estimate.LowerUSD, 1e-9)
			require.Nil(t, estimate.UpperUSD)
			require.Equal(t, f.at.Add(time.Second), *estimate.SampleFrom)
			require.Equal(t, f.at.Add(2*time.Minute+time.Second), *estimate.SampleTo)
			groups, err := f.repo.getOpenAIQuotaObservations(t.Context(), f.member, "main", f.at.Add(2*time.Minute+time.Second))
			require.NoError(t, err)
			require.Len(t, groups["7d"], 4, "历史周期和本周期都应由 SQL 重建")
			for _, reading := range groups["7d"] {
				require.Equal(t, int64(1), reading.Boundary)
				require.InDelta(t, .1, reading.BoundaryCostUSD, 1e-10)
				require.False(t, reading.BoundaryCostUnknown)
				require.Zero(t, reading.Pending)
			}

			for _, state := range []string{"no_growth", "pending_usage", "observation_stale"} {
				at := f.at.Add(3 * time.Minute)
				if state == "pending_usage" {
					at = f.at.Add(4 * time.Minute)
					require.NoError(t, f.repo.BeginOpenAIConsumption(t.Context(), "current-pending", 3, f.member, "main", at.Add(-30*time.Second)))
				}
				if state != "observation_stale" {
					insertQuotaTestObservation(t, db, f.account, at, currentReset, 604800, 46)
				} else {
					at = f.at.Add(35 * time.Minute)
				}
				got, err := f.repo.GetOpenAIQuotaEstimates(t.Context(), f.member, "main", at.Add(time.Second))
				require.NoError(t, err)
				require.Equal(t, "collecting", got["7d"].Status)
				require.Equal(t, state, got["7d"].Reason)
				require.True(t, got["7d"].Historical)
				require.InDelta(t, 68, *got["7d"].TotalUSD, 1e-9, "SQL 重建后应回退本周期 68，不能回弹到上期 723.36")
				require.Equal(t, estimate.LowerUSD, got["7d"].LowerUSD)
				require.Equal(t, estimate.UpperUSD, got["7d"].UpperUSD)
				require.Equal(t, estimate.SampleFrom, got["7d"].SampleFrom)
				require.Equal(t, estimate.SampleTo, got["7d"].SampleTo)
			}
		})
	}
}
