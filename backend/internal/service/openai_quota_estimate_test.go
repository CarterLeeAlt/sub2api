//go:build unit

package service

import (
	"encoding/json"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func quotaEstimateReadings() []OpenAIQuotaObservation {
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	var readings []OpenAIQuotaObservation
	for i, used := range []float64{40, 48, 60} {
		cost := 100 + (used-40)/2
		readings = append(readings, OpenAIQuotaObservation{MemberIdentity: "member", Pool: "main", Window: "7d", Present: true, Verified: true,
			QueryStarted: start.Add(time.Duration(i) * time.Hour), QueryEnded: start.Add(time.Duration(i)*time.Hour + time.Second), PeriodStart: start.Add(-2 * 24 * time.Hour), ResetAt: start.Add(5 * 24 * time.Hour), WindowSeconds: 604800, Plan: "business", UsedPercent: used, CostUSD: cost, Requests: int64(i + 100), Workloads: map[string]float64{"model:standard:price": cost}})
	}
	return readings
}

func TestOpenAIQuotaEstimatePairedDeltas(t *testing.T) {
	readings := quotaEstimateReadings()
	got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.NotNil(t, got.TotalUSD)
	require.InDelta(t, 50, *got.TotalUSD, 1e-10)
	require.InDelta(t, 1000.0/21, *got.LowerUSD, 1e-10)
	require.InDelta(t, 1000.0/19, *got.UpperUSD, 1e-10)
	require.Equal(t, 3, got.Samples)
	require.Equal(t, 20.0, got.PercentDelta)
	require.Equal(t, 10.0, got.CostDeltaUSD)
	for i := range readings {
		readings[i].CostUSD -= 100
		readings[i].Workloads["model:standard:price"] -= 100
	}
	require.Equal(t, *got.TotalUSD, *EstimateOpenAIQuota(readings, readings[2].QueryEnded).TotalUSD, "onboarding cost cannot change capacity")
}

func TestOpenAIQuotaEstimateQualityAndBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*OpenAIQuotaObservation)
	}{
		{"pending", "pending_usage", func(r *OpenAIQuotaObservation) { r.Pending = 1 }},
		{"stream_crossing", "boundary_overlap", func(r *OpenAIQuotaObservation) { r.Boundary = 1 }},
		{"missing_price", "incomplete_usage", func(r *OpenAIQuotaObservation) { r.Incomplete = 1 }},
		{"percentage_regression", "window_changed", func(r *OpenAIQuotaObservation) { r.UsedPercent = 3 }},
		{"member_changed", "window_changed", func(r *OpenAIQuotaObservation) { r.MemberIdentity = "other" }},
		{"seat_changed", "window_changed", func(r *OpenAIQuotaObservation) { r.Plan = "premium" }},
		{"spark", "window_changed", func(r *OpenAIQuotaObservation) { r.Pool = "spark" }},
		{"redemption", "window_changed", func(r *OpenAIQuotaObservation) { r.ResetMarker = "confirmed" }},
		{"schedule", "window_changed", func(r *OpenAIQuotaObservation) { r.ResetAt = r.ResetAt.Add(time.Hour) }},
		{"no_five_hour", "unverified_observation", func(r *OpenAIQuotaObservation) { r.Present = false }},
		{"missing_absolute_reset", "unverified_observation", func(r *OpenAIQuotaObservation) { r.Verified = false }},
		{"new_workload", "", func(r *OpenAIQuotaObservation) { r.Workloads["new:fast:price"] = 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readings := quotaEstimateReadings()
			tc.change(&readings[2])
			got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
			if tc.name == "no_five_hour" || tc.name == "member_changed" || tc.name == "seat_changed" || tc.name == "spark" {
				require.Nil(t, got.TotalUSD)
			} else {
				require.NotNil(t, got.TotalUSD)
				require.InDelta(t, 50, *got.TotalUSD, 1e-10)
			}
			require.Equal(t, tc.reason, got.Reason)
		})
	}
}

func TestOpenAIQuotaEstimateLateUsageAndHistoricalEstimate(t *testing.T) {
	readings := quotaEstimateReadings()
	readings[2].Pending = 1
	initial := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.True(t, initial.Historical)
	require.InDelta(t, 50, *initial.TotalUSD, 1e-10)
	readings[2].Pending = 0
	require.InDelta(t, 50, *EstimateOpenAIQuota(readings, readings[2].QueryEnded).TotalUSD, 1e-10)
	next := readings[2]
	next.QueryStarted = next.QueryStarted.Add(time.Hour)
	next.QueryEnded = next.QueryEnded.Add(time.Hour)
	next.Pending = 1
	got := EstimateOpenAIQuota(append(readings, next), next.QueryEnded)
	require.True(t, got.Historical)
	require.Equal(t, "pending_usage", got.Reason)
	require.InDelta(t, 50, *got.TotalUSD, 1e-10)
	next.Plan = "premium"
	got = EstimateOpenAIQuota(append(readings, next), next.QueryEnded)
	require.False(t, got.Historical, "different seat cannot inherit prior estimate")
	require.Equal(t, "pending_usage", got.Reason)
	require.Nil(t, got.TotalUSD)
}

func TestOpenAIQuotaEstimateWorkloadIntervals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mixes  []map[string]float64
		ready  bool
		reason string
	}{
		{"稳定混合比例", []map[string]float64{{"a": 100, "b": 100}, {"a": 103, "b": 101}, {"a": 107.5, "b": 102.5}}, true, ""},
		{"模型退出", []map[string]float64{{"a": 100, "b": 100}, {"a": 102, "b": 102}, {"a": 102, "b": 108}}, true, ""},
		{"相同模型集合改变比例", []map[string]float64{{"a": 100, "b": 100}, {"a": 103, "b": 101}, {"a": 104.5, "b": 105.5}}, true, ""},
		{"档位变更", []map[string]float64{{}, {"a:standard:v1": 4}, {"a:standard:v1": 4, "a:priority:v1": 6}}, true, ""},
		{"价格版本变更", []map[string]float64{{}, {"a:standard:v1": 4}, {"a:standard:v1": 4, "a:standard:v2": 6}}, true, ""},
		{"累计工作负载回退", []map[string]float64{{"a": 100}, {"a": 104}, {"a": 102}}, false, "incomplete_usage"},
		{"缺少工作负载明细", []map[string]float64{{}, {}, {}}, false, "incomplete_usage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readings := quotaEstimateReadings()
			for i := range readings {
				readings[i].Workloads = tc.mixes[i]
			}
			got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
			require.Equal(t, tc.reason, got.Reason)
			if tc.ready {
				require.Equal(t, "ready", got.Status)
				require.Equal(t, 3, got.Samples)
				require.NotNil(t, got.TotalUSD)
				require.InDelta(t, 50, *got.TotalUSD, 1e-10)
			} else {
				require.Equal(t, "collecting", got.Status)
				if tc.name == "缺少工作负载明细" {
					require.False(t, got.Historical)
					require.Nil(t, got.TotalUSD)
				} else {
					require.True(t, got.Historical)
					require.NotNil(t, got.TotalUSD)
				}
			}
		})
	}
}

func TestOpenAIQuotaEstimateWorkloadVarianceUsesPairedRange(t *testing.T) {
	readings := quotaEstimateReadings()
	readings[0].CostUSD = 200
	readings[0].Workloads = map[string]float64{"text": 100, "image": 100}
	readings[1].UsedPercent = 50
	readings[1].CostUSD = 205
	readings[1].Workloads = map[string]float64{"text": 105, "image": 100}
	readings[2].UsedPercent = 60
	readings[2].CostUSD = 225
	readings[2].Workloads = map[string]float64{"text": 105, "image": 120}
	got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.InDelta(t, 125, *got.TotalUSD, 1e-10)
	require.InDelta(t, 2500.0/21, *got.LowerUSD, 1e-10)
	require.InDelta(t, 2500.0/19, *got.UpperUSD, 1e-10)
}

func TestOpenAIQuotaEstimateImmediateSamplesAndPercent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		percents []float64
		ready    bool
	}{
		{"仅一次观测", []float64{40}, false},
		{"仅两次观测", []float64{40, 60}, true},
		{"百分比零增长", []float64{40, 40, 40}, false},
		{"不足五个百分点", []float64{40, 41, 44}, true},
		{"一个百分点", []float64{40, 40.5, 41}, true},
		{"半个百分点", []float64{40, 40.25, 40.5}, true},
		{"达到五个百分点", []float64{40, 41, 45}, true},
		{"零增长观测继续累计", []float64{40, 40, 45}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readings := quotaEstimateReadings()[:len(tc.percents)]
			for i, percent := range tc.percents {
				readings[i].UsedPercent = percent
				readings[i].CostUSD = 100 + (percent-40)/2
				readings[i].Workloads = map[string]float64{"a": readings[i].CostUSD}
			}
			got := EstimateOpenAIQuota(readings, readings[len(readings)-1].QueryEnded)
			if tc.ready {
				require.Equal(t, len(tc.percents), got.Samples)
				require.Equal(t, "ready", got.Status)
				require.NotNil(t, got.TotalUSD)
				require.InDelta(t, 50, *got.TotalUSD, 1e-10)
			} else {
				require.Nil(t, got.TotalUSD)
				require.Equal(t, "collecting", got.Status)
				require.False(t, got.Historical)
				if len(tc.percents) == 1 {
					require.Equal(t, "insufficient_samples", got.Reason)
					require.Zero(t, got.PercentDelta)
					require.Zero(t, got.CostDeltaUSD)
				} else {
					require.Equal(t, "no_growth", got.Reason)
				}
			}
		})
	}
}

func TestOpenAIQuotaEstimateSkippedAndDuplicateReadings(t *testing.T) {
	readings := quotaEstimateReadings()
	next := readings[2]
	next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Hour), next.QueryEnded.Add(time.Hour)
	next.UsedPercent, next.CostUSD, next.Requests = 64, 112, 103
	next.Workloads = map[string]float64{"model:standard:price": 112}
	readings[1].Boundary = 1
	got := EstimateOpenAIQuota(append(readings, next), next.QueryEnded)
	require.Equal(t, 4, got.Samples, "已结算且边界金额已知的观测参与配对")
	require.NotNil(t, got.TotalUSD)
	require.InDelta(t, 50, *got.TotalUSD, 1e-10)

	readings = quotaEstimateReadings()
	duplicate := readings[2]
	duplicate.QueryEnded = duplicate.QueryEnded.Add(-time.Millisecond)
	duplicate.CostUSD = 999
	future := next
	future.CostUSD = 999
	unordered := []OpenAIQuotaObservation{future, duplicate, readings[0], readings[2], readings[1]}
	got = EstimateOpenAIQuota(unordered, readings[2].QueryEnded)
	require.Equal(t, 3, got.Samples)
	require.Equal(t, readings[2].QueryEnded, *got.UpdatedAt)
	require.Equal(t, 110.0, got.WindowCostUSD)
	require.Equal(t, future, unordered[0], "估算不得重排调用方切片")
	require.InDelta(t, 50, *got.TotalUSD, 1e-10)
}

func TestOpenAIQuotaEstimateInvalidAndRegressedReadings(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*OpenAIQuotaObservation)
	}{
		{"未知身份", "identity_unknown", func(r *OpenAIQuotaObservation) { r.MemberIdentity = "" }},
		{"未知席位", "unverified_observation", func(r *OpenAIQuotaObservation) { r.Plan = "" }},
		{"缺少周期起点", "unverified_observation", func(r *OpenAIQuotaObservation) { r.PeriodStart = time.Time{} }},
		{"非有限百分比", "unverified_observation", func(r *OpenAIQuotaObservation) { r.UsedPercent = math.NaN() }},
		{"无穷费用", "unverified_observation", func(r *OpenAIQuotaObservation) { r.CostUSD = math.Inf(1) }},
		{"非法工作负载", "unverified_observation", func(r *OpenAIQuotaObservation) { r.Workloads["bad"] = math.NaN() }},
		{"费用低于上一可靠观测", "incomplete_usage", func(r *OpenAIQuotaObservation) { r.CostUSD = 102 }},
		{"请求数低于上一可靠观测", "incomplete_usage", func(r *OpenAIQuotaObservation) { r.Requests = 100 }},
		{"实际周期起点变化", "window_changed", func(r *OpenAIQuotaObservation) { r.PeriodStart = r.QueryStarted.Add(-time.Hour) }},
		{"周与短窗切换", "window_changed", func(r *OpenAIQuotaObservation) { r.Window = "5h" }},
		{"观测跨越重置", "unverified_observation", func(r *OpenAIQuotaObservation) { r.ResetAt = r.QueryEnded }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readings := quotaEstimateReadings()
			tc.change(&readings[2])
			got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
			if tc.name == "未知身份" || tc.name == "未知席位" || tc.name == "周与短窗切换" {
				require.Nil(t, got.TotalUSD)
			} else {
				require.NotNil(t, got.TotalUSD)
				require.True(t, got.Historical)
			}
			// 观测跨重置同时满足过期条件，最终展示过期原因。
			if tc.name == "观测跨越重置" {
				require.Equal(t, "observation_stale", got.Reason)
			} else {
				require.Equal(t, tc.reason, got.Reason)
			}
		})
	}
}

func TestOpenAIQuotaEstimateHistoricalScopeAndWorkload(t *testing.T) {
	readings := quotaEstimateReadings()
	stale := EstimateOpenAIQuota(readings, readings[2].QueryEnded.Add(31*time.Minute))
	require.True(t, stale.Historical)
	require.Equal(t, "observation_stale", stale.Reason)
	require.Equal(t, readings[2].QueryEnded, *stale.SampleTo)
	for _, change := range []func(*OpenAIQuotaObservation){
		func(r *OpenAIQuotaObservation) { r.Present = false },
		func(r *OpenAIQuotaObservation) { r.Window, r.CostUSD = "5h", 0 },
		func(r *OpenAIQuotaObservation) { r.MemberIdentity, r.CostUSD = "another", 0 },
	} {
		next := readings[2]
		next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Hour), next.QueryEnded.Add(time.Hour)
		change(&next)
		got := EstimateOpenAIQuota(append(readings, next), next.QueryEnded)
		require.Nil(t, got.TotalUSD, "窗口缺席或归属变化不能继承旧容量")
		require.False(t, got.Historical)
	}

	reset := readings[2]
	reset.QueryStarted, reset.QueryEnded = reset.QueryStarted.Add(time.Hour), reset.QueryEnded.Add(time.Hour)
	reset.ResetMarker, reset.UsedPercent, reset.CostUSD, reset.Requests = "兑换", 0, 0, 0
	reset.Workloads = map[string]float64{}
	got := EstimateOpenAIQuota(append(readings, reset), reset.QueryEnded)
	require.True(t, got.Historical)
	require.Equal(t, readings[2].QueryEnded, *got.SampleTo)
	require.Equal(t, 0.0, got.WindowCostUSD)
	next := reset
	next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Hour), next.QueryEnded.Add(time.Hour)
	next.UsedPercent, next.CostUSD, next.Requests = 8, 4, 1
	next.Workloads = map[string]float64{"new:priority:price": 4}
	got = EstimateOpenAIQuota(append(readings, reset, next), next.QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.False(t, got.Historical)
	require.Equal(t, 2, got.Samples)
	require.InDelta(t, 50, *got.TotalUSD, 1e-10)
}

func TestOpenAIQuotaEstimatePositiveFractionalGrowth(t *testing.T) {
	for _, delta := range []float64{0, .5, 1, 1.5, 5} {
		t.Run(fmt.Sprintf("percent_%g", delta), func(t *testing.T) {
			readings := quotaEstimateReadings()
			for i := range readings {
				readings[i].UsedPercent = 40 + delta*float64(i)/2
			}
			got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
			if delta == 0 {
				require.Equal(t, "no_growth", got.Reason)
				require.False(t, got.Historical)
				require.Nil(t, got.TotalUSD)
				return
			}
			require.Equal(t, 3, got.Samples)
			require.Equal(t, "ready", got.Status)
			require.InDelta(t, 1000/delta, *got.TotalUSD, 1e-9)
			require.InDelta(t, 1000/(delta+1), *got.LowerUSD, 1e-9)
			if delta <= 1 {
				require.Nil(t, got.UpperUSD)
				require.Equal(t, "low_percent_delta", got.Reason)
			} else {
				require.InDelta(t, 1000/(delta-1), *got.UpperUSD, 1e-9)
			}
			stale := EstimateOpenAIQuota(readings, readings[2].QueryEnded.Add(time.Hour))
			require.True(t, stale.Historical)
			require.Equal(t, got.TotalUSD, stale.TotalUSD)
			require.Equal(t, got.UpperUSD, stale.UpperUSD)
			_, err := json.Marshal(got)
			require.NoError(t, err)
		})
	}
}

func TestOpenAIQuotaEstimateStableIncompleteBaseline(t *testing.T) {
	readings := quotaEstimateReadings()
	for i := range readings {
		readings[i].Incomplete = 1
	}
	got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.Equal(t, int64(1), got.IncompleteRequests)
	require.InDelta(t, 50, *got.TotalUSD, 1e-9)
	// A newly discovered gap invalidates that pair; the next positive pair
	// with a stable missing count establishes a comparable baseline.
	for i := range 3 {
		next := readings[len(readings)-1]
		next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Hour), next.QueryEnded.Add(time.Hour)
		next.Incomplete = 2
		next.UsedPercent += 2
		next.CostUSD++
		next.Workloads = map[string]float64{"model:standard:price": next.CostUSD}
		readings = append(readings, next)
		got = EstimateOpenAIQuota(readings, next.QueryEnded)
		if i == 0 {
			require.Equal(t, "collecting", got.Status)
			require.True(t, got.Historical)
		} else {
			require.Equal(t, "ready", got.Status)
			require.False(t, got.Historical)
			require.Equal(t, i+1, got.Samples)
		}
	}
	require.Equal(t, int64(2), got.IncompleteRequests)
}

func TestBuildOpenAIQuotaObservationsRequiresAbsoluteReset(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	started := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	reset := started.Add(5 * time.Hour)
	updates := map[string]any{
		"codex_wham_query_started_at": started.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": started.Add(time.Second).Format(time.RFC3339Nano),
		"codex_wham_pool": "main", "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
		"codex_wham_5h_window_present": true, "codex_wham_5h_window_seconds": 18000, "codex_wham_5h_used_percent": 40.0, "codex_wham_5h_reported_reset_at": int(reset.Unix()),
	}
	readings := BuildOpenAIQuotaObservations(account, updates)
	require.Len(t, readings, 2)
	require.False(t, readings[0].Verified, "缺少实际绝对截止时刻不能用接收时间代替")
	updates["codex_wham_5h_reset_at"] = reset.Format(time.RFC3339Nano)
	readings = BuildOpenAIQuotaObservations(account, updates)
	require.True(t, readings[0].Verified)
	require.Equal(t, started, readings[0].PeriodStart)
	require.False(t, readings[1].Present)
	updates["codex_wham_5h_reset_at"] = started.Format(time.RFC3339Nano)
	require.False(t, BuildOpenAIQuotaObservations(account, updates)[0].Verified)
	updates["codex_wham_5h_reset_at"] = reset.Add(5 * time.Second).Format(time.RFC3339Nano)
	readings = BuildOpenAIQuotaObservations(account, updates)
	require.True(t, readings[0].Verified)
	require.Equal(t, started, readings[0].PeriodStart, "周期起点的容差修正不能超过查询开始时刻")
	updates["codex_wham_5h_reset_at"] = reset.Add(6 * time.Second).Format(time.RFC3339Nano)
	require.False(t, BuildOpenAIQuotaObservations(account, updates)[0].Verified)
}

func TestOpenAIQuotaEstimateInitialAndZeroBaseline(t *testing.T) {
	for _, tc := range []struct {
		name                                  string
		baseCost, baseUsed, cost, used, total float64
		pair                                  bool
		reason                                string
	}{
		{"单次有消耗", 0, 0, 2.01, 1, 0, false, "insufficient_samples"},
		{"单次小于一个百分点", 0, 0, 2, .5, 0, false, "insufficient_samples"},
		{"完整周期从零起步", 0, 0, 2.01, 1, 201, true, "low_percent_delta"},
		{"中途接入正增量", 100, 40, 104, 48, 50, true, ""},
		{"仅费用不变", 2, 0, 2, 4, 0, true, "no_growth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readings := quotaEstimateReadings()[:2]
			readings[0].CostUSD, readings[0].UsedPercent = tc.baseCost, tc.baseUsed
			readings[1].CostUSD, readings[1].UsedPercent = tc.cost, tc.used
			for i := range readings {
				readings[i].Workloads = map[string]float64{"model": readings[i].CostUSD}
			}
			if !tc.pair {
				readings = readings[1:]
			}
			got := EstimateOpenAIQuota(readings, readings[len(readings)-1].QueryEnded)
			require.Equal(t, tc.reason, got.Reason)
			require.False(t, got.Historical)
			require.Equal(t, len(readings), got.Samples)
			if tc.total == 0 {
				require.Equal(t, "collecting", got.Status)
				require.Nil(t, got.TotalUSD)
				return
			}
			require.Equal(t, "ready", got.Status)
			require.NotNil(t, got.TotalUSD)
			require.InDelta(t, tc.total, *got.TotalUSD, 1e-9)
			cost, percent := tc.cost-tc.baseCost, tc.used-tc.baseUsed
			require.Equal(t, cost, got.CostDeltaUSD)
			require.Equal(t, percent, got.PercentDelta)
			require.InDelta(t, cost/(percent+1)*100, *got.LowerUSD, 1e-9)
			if percent <= 1 {
				require.Nil(t, got.UpperUSD)
			} else {
				require.InDelta(t, cost/(percent-1)*100, *got.UpperUSD, 1e-9)
			}
		})
	}
	for _, reason := range []string{"pending_usage", "boundary_overlap"} {
		t.Run(reason, func(t *testing.T) {
			reading := quotaEstimateReadings()[0]
			if reason == "pending_usage" {
				reading.Pending = 1
			} else {
				reading.Boundary = 1
			}
			got := EstimateOpenAIQuota([]OpenAIQuotaObservation{reading}, reading.QueryEnded)
			require.Equal(t, "collecting", got.Status)
			if reason == "pending_usage" {
				require.Equal(t, reason, got.Reason)
				require.Zero(t, got.Samples)
			} else {
				require.Equal(t, "insufficient_samples", got.Reason)
				require.Equal(t, 1, got.Samples)
			}
			require.Nil(t, got.TotalUSD)
			stale := EstimateOpenAIQuota([]OpenAIQuotaObservation{reading}, reading.QueryEnded.Add(time.Hour))
			require.False(t, stale.Historical)
			require.Equal(t, "observation_stale", stale.Reason)
			require.Equal(t, got.TotalUSD, stale.TotalUSD)
		})
	}
}

func TestOpenAIQuotaEstimateResetJitterAndRealChanges(t *testing.T) {
	for _, jitter := range []time.Duration{-5 * time.Second, -time.Second, time.Second, 5 * time.Second} {
		t.Run(jitter.String(), func(t *testing.T) {
			readings := quotaEstimateReadings()
			readings[1].ResetAt = readings[1].ResetAt.Add(jitter)
			readings[1].PeriodStart = readings[1].PeriodStart.Add(jitter)
			got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.Equal(t, 3, got.Samples)
			require.InDelta(t, 50, *got.TotalUSD, 1e-9)
		})
	}
	for _, change := range []func(*OpenAIQuotaObservation){
		func(r *OpenAIQuotaObservation) { r.ResetAt = r.ResetAt.Add(5*time.Second + time.Nanosecond) },
		func(r *OpenAIQuotaObservation) { r.PeriodStart = r.PeriodStart.Add(-5*time.Second - time.Nanosecond) },
		func(r *OpenAIQuotaObservation) { r.WindowSeconds++ },
		func(r *OpenAIQuotaObservation) { r.Plan = "premium" },
		func(r *OpenAIQuotaObservation) { r.ResetMarker = "redemption" },
		func(r *OpenAIQuotaObservation) { r.MemberIdentity = "other" },
		func(r *OpenAIQuotaObservation) { r.Pool = "spark" },
		func(r *OpenAIQuotaObservation) { r.Window = "5h" },
		func(r *OpenAIQuotaObservation) { r.Present = false },
	} {
		base := quotaEstimateReadings()[0]
		changed := base
		change(&changed)
		require.False(t, quotaObservationSegmentEqual(base, changed))
	}
	readings := quotaEstimateReadings()
	readings[2].UsedPercent = 1
	readings[2].ResetAt = readings[2].ResetAt.Add(time.Second)
	got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.Equal(t, "window_changed", got.Reason)
	require.True(t, got.Historical)
	require.InDelta(t, 50, *got.TotalUSD, 1e-9)
}

func TestOpenAIQuotaEstimateLegacyJitterCostRegressionKeepsCapacity(t *testing.T) {
	readings := quotaEstimateReadings()
	readings[2].PeriodStart = readings[2].PeriodStart.Add(time.Second)
	readings[2].ResetAt = readings[2].ResetAt.Add(time.Second)
	readings[2].CostUSD = 102
	readings[2].Workloads = map[string]float64{"model:standard:price": 102}
	got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.Equal(t, "incomplete_usage", got.Reason)
	require.True(t, got.Historical)
	require.InDelta(t, 50, *got.TotalUSD, 1e-9)
	// 已有库中的漏单累计不能当作正常增量；从倒退后的基线重新配对。
	next := readings[2]
	next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Hour), next.QueryEnded.Add(time.Hour)
	next.UsedPercent, next.CostUSD = 64, 104
	next.Workloads = map[string]float64{"model:standard:price": 104}
	got = EstimateOpenAIQuota(append(readings, next), next.QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.False(t, got.Historical)
	require.Equal(t, 2, got.Samples)
	require.InDelta(t, 50, *got.TotalUSD, 1e-9)
}

func TestOpenAIQuotaEstimatePreexistingQuotaWaitsForPositivePercentDelta(t *testing.T) {
	readings := quotaEstimateReadings()
	readings[0].CostUSD, readings[0].UsedPercent = 0, 45
	readings[0].Workloads = map[string]float64{}
	readings[1].CostUSD, readings[1].UsedPercent = 0.41, 45
	readings[1].Workloads = map[string]float64{"gpt-6-astra": 0.41}
	readings[2].CostUSD, readings[2].UsedPercent = 0.68, 46
	readings[2].Workloads = map[string]float64{"gpt-6-astra": 0.68}

	// Pre-existing 45% quota with $0 recorded must NOT produce a bogus $0.41/45% = $0.91 T.
	waiting := EstimateOpenAIQuota(readings[:2], readings[1].QueryEnded)
	require.Equal(t, "collecting", waiting.Status)
	require.Equal(t, "no_growth", waiting.Reason)
	require.Nil(t, waiting.TotalUSD)

	// Immediately displays real incremental capacity on the very first +1% tick.
	ready := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.Equal(t, "ready", ready.Status)
	require.NotNil(t, ready.TotalUSD)
	require.InDelta(t, 68, *ready.TotalUSD, 1e-9)
}

func TestOpenAIQuotaEstimateBoundaryOverlapSmoothlyUpdatesLargeSpan(t *testing.T) {
	readings := quotaEstimateReadings()
	// Base at 45%/$0, clean sample at 52%/$4.90 ($70), then busy boundary_overlap at 55%/$6.60 ($66).
	readings[0].UsedPercent, readings[0].CostUSD = 45, 0
	readings[0].Workloads = map[string]float64{}
	readings[1].UsedPercent, readings[1].CostUSD = 52, 4.9
	readings[1].Workloads = map[string]float64{"gpt-6-astra": 4.9}
	readings[2].UsedPercent, readings[2].CostUSD = 55, 6.6
	readings[2].Workloads = map[string]float64{"gpt-6-astra": 6.6}
	readings[2].Boundary = 1

	got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.Equal(t, "boundary_overlap", got.Reason)
	require.False(t, got.Historical)
	require.NotNil(t, got.TotalUSD)
	require.InDelta(t, 66, *got.TotalUSD, 1e-9)
}

func TestCodexWindowStatsStartResetJitterBuffer(t *testing.T) {
	now := time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC)
	reset := now.Add(4 * time.Hour)
	idle := codexWindowStatsStart(&UsageProgress{Utilization: 0, ResetsAt: &reset}, 5*time.Hour, now)
	require.Equal(t, reset.Add(-5*time.Hour), idle)
	active := codexWindowStatsStart(&UsageProgress{Utilization: 12, ResetsAt: &reset}, 5*time.Hour, now)
	require.Equal(t, reset.Add(-5*time.Hour-OpenAIQuotaObservationResetJitter), active)
}
