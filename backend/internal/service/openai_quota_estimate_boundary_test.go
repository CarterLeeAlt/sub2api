//go:build unit

package service

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEstimateOpenAIQuotaOnboardingRealBaselines(t *testing.T) {
	for _, baseline := range []struct {
		percent, cost float64
	}{
		{45, 0}, {45, 100}, {0, .17},
	} {
		for _, boundary := range []int64{0, 1} {
			t.Run(fmt.Sprintf("percent_%g_cost_%g_boundary_%d", baseline.percent, baseline.cost, boundary), func(t *testing.T) {
				readings := quotaEstimateReadings()
				for i, delta := range []float64{0, .41, .68} {
					readings[i].UsedPercent = baseline.percent
					readings[i].CostUSD = baseline.cost + delta
					readings[i].Workloads = map[string]float64{"model": readings[i].CostUSD}
					readings[i].Boundary = boundary
					readings[i].BoundaryCostUSD = float64(boundary) * .1
				}
				readings[2].UsedPercent++
				for length := 1; length <= 2; length++ {
					got := EstimateOpenAIQuota(readings[:length], readings[length-1].QueryEnded)
					require.Equal(t, "collecting", got.Status)
					require.Nil(t, got.TotalUSD)
					require.False(t, got.Historical)
				}
				got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
				require.Equal(t, "ready", got.Status)
				require.Equal(t, "low_percent_delta", got.Reason)
				require.False(t, got.Historical)
				require.InDelta(t, 68, *got.TotalUSD, 1e-9)
				require.Equal(t, 3, got.Samples)
				require.Equal(t, readings[0].QueryEnded, *got.SampleFrom)
				require.Equal(t, readings[2].QueryEnded, *got.SampleTo)
			})
		}
	}
}

func TestEstimateOpenAIQuotaBoundaryFormula(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		percent, fromCost, toCost float64
	}{
		{"zero_boundary", 2, 0, 0},
		{"small_boundary", 2, .1, .2},
		{"large_end_boundary", 2, .1, 50},
		{"zero_lower", 2, 4, .2},
		{"clamped_lower", 2, 10, .2},
		{"one_percent", 1, .1, .2},
		{"fractional_percent", .5, .1, .2},
		{"just_above_one_percent", 1.5, .1, .2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readings := quotaEstimateReadings()[:2]
			readings[1].UsedPercent = readings[0].UsedPercent + tc.percent
			readings[0].Boundary, readings[1].Boundary = 1, 2
			readings[0].BoundaryCostUSD, readings[1].BoundaryCostUSD = tc.fromCost, tc.toCost
			got := EstimateOpenAIQuota(readings, readings[1].QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.Equal(t, 2, got.Samples)
			require.False(t, got.Historical)
			require.InDelta(t, 400/tc.percent, *got.TotalUSD, 1e-9)
			require.InDelta(t, 100*math.Max(0, 4-tc.fromCost)/(tc.percent+1), *got.LowerUSD, 1e-9)
			if tc.percent <= 1 {
				require.Nil(t, got.UpperUSD)
				require.Equal(t, "low_percent_delta", got.Reason)
			} else {
				require.InDelta(t, 100*(4+tc.toCost)/(tc.percent-1), *got.UpperUSD, 1e-9)
				require.Equal(t, "boundary_overlap", got.Reason)
			}
		})
	}
}

func TestEstimateOpenAIQuotaContinuousBoundaryAcrossCycles(t *testing.T) {
	readings := quotaEstimateReadings()[:2]
	readings[1].CostUSD = readings[0].CostUSD + 723.36*.08
	readings[1].Workloads = map[string]float64{"model:standard:price": readings[1].CostUSD}
	old := EstimateOpenAIQuota(readings, readings[1].QueryEnded)
	require.InDelta(t, 723.36, *old.TotalUSD, 1e-9)
	for i, sample := range []struct{ percent, cost float64 }{{45, 0}, {47, 1.36}, {50, 3.5}} {
		next := readings[len(readings)-1]
		next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Hour), next.QueryEnded.Add(time.Hour)
		if i == 0 {
			next.PeriodStart, next.ResetAt = next.QueryStarted, next.QueryStarted.Add(7*24*time.Hour)
			next.ResetMarker = "cycle_21"
		}
		next.UsedPercent, next.CostUSD, next.Requests = sample.percent, sample.cost, int64(i)
		next.Workloads = map[string]float64{"model": sample.cost}
		next.Boundary, next.BoundaryCostUSD = 2, .1
		readings = append(readings, next)
		got := EstimateOpenAIQuota(readings, next.QueryEnded)
		if i == 0 {
			require.Equal(t, "collecting", got.Status)
			require.True(t, got.Historical)
			require.InDelta(t, 723.36, *got.TotalUSD, 1e-9)
			require.Equal(t, readings[0].QueryEnded, *got.SampleFrom)
			require.Equal(t, readings[1].QueryEnded, *got.SampleTo)
			continue
		}
		require.Equal(t, "ready", got.Status)
		require.False(t, got.Historical)
		require.Equal(t, i+1, got.Samples)
		require.InDelta(t, 100*sample.cost/(sample.percent-45), *got.TotalUSD, 1e-9)
		require.Equal(t, readings[2].QueryEnded, *got.SampleFrom)
		require.Equal(t, next.QueryEnded, *got.SampleTo)
	}
	latest := EstimateOpenAIQuota(readings, readings[4].QueryEnded)
	require.InDelta(t, 70, *latest.TotalUSD, 1e-9)
	for _, reason := range []string{"pending_usage", "no_growth", "observation_stale", "boundary_overlap"} {
		t.Run(reason, func(t *testing.T) {
			input := append([]OpenAIQuotaObservation(nil), readings...)
			next := readings[4]
			now := next.QueryEnded.Add(31 * time.Minute)
			if reason != "observation_stale" {
				next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Minute), next.QueryEnded.Add(time.Minute)
				next.Pending = 0
				if reason == "pending_usage" {
					next.Pending = 1
				}
				if reason == "boundary_overlap" {
					next.BoundaryCostUnknown = true
				}
				input = append(input, next)
				now = next.QueryEnded
			}
			got := EstimateOpenAIQuota(input, now)
			require.Equal(t, "collecting", got.Status)
			require.Equal(t, reason, got.Reason)
			require.True(t, got.Historical)
			require.Equal(t, latest.TotalUSD, got.TotalUSD)
			require.Equal(t, latest.LowerUSD, got.LowerUSD)
			require.Equal(t, latest.UpperUSD, got.UpperUSD)
			require.Equal(t, latest.SampleFrom, got.SampleFrom)
			require.Equal(t, latest.SampleTo, got.SampleTo)
			require.Equal(t, latest.Samples, got.Samples)
			require.Equal(t, latest.CostDeltaUSD, got.CostDeltaUSD)
			require.Equal(t, latest.PercentDelta, got.PercentDelta)
			require.Equal(t, next.QueryEnded, *got.UpdatedAt)
		})
	}
}

func TestEstimateOpenAIQuotaCleanBaselineTransition(t *testing.T) {
	for _, unchanged := range []bool{false, true} {
		t.Run(fmt.Sprintf("unchanged_%t", unchanged), func(t *testing.T) {
			readings := quotaEstimateReadings()
			readings[0].Boundary, readings[0].BoundaryCostUSD = 1, 2
			readings[1].Boundary, readings[1].BoundaryCostUSD = 1, 1
			if unchanged {
				readings[2].UsedPercent, readings[2].CostUSD = readings[1].UsedPercent, readings[1].CostUSD
				readings[2].Workloads = readings[1].Workloads
			}
			transition := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
			if unchanged {
				require.Equal(t, "no_growth", transition.Reason)
				require.True(t, transition.Historical)
				require.Equal(t, readings[1].QueryEnded, *transition.SampleTo)
			} else {
				require.Equal(t, "ready", transition.Status)
				require.Equal(t, "boundary_overlap", transition.Reason)
				require.Equal(t, readings[0].QueryEnded, *transition.SampleFrom)
				require.Equal(t, readings[2].QueryEnded, *transition.SampleTo)
				require.InDelta(t, 800.0/21, *transition.LowerUSD, 1e-9)
			}
			next := readings[2]
			next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Hour), next.QueryEnded.Add(time.Hour)
			next.UsedPercent += 2
			next.CostUSD += 2
			next.Requests++
			next.Workloads = map[string]float64{"model:standard:price": next.CostUSD}
			got := EstimateOpenAIQuota(append(readings, next), next.QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.Empty(t, got.Reason)
			require.False(t, got.Historical)
			require.Equal(t, 2, got.Samples)
			require.InDelta(t, 100, *got.TotalUSD, 1e-9)
			require.InDelta(t, 200.0/3, *got.LowerUSD, 1e-9)
			require.InDelta(t, 200, *got.UpperUSD, 1e-9)
			require.Equal(t, readings[2].QueryEnded, *got.SampleFrom)
			require.Equal(t, next.QueryEnded, *got.SampleTo)
			readings = append(readings, next)
			next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Hour), next.QueryEnded.Add(time.Hour)
			next.UsedPercent += 2
			next.CostUSD += 3
			next.Requests++
			next.Workloads = map[string]float64{"model:standard:price": next.CostUSD}
			next.Boundary, next.BoundaryCostUSD = 1, .25
			got = EstimateOpenAIQuota(append(readings, next), next.QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.Equal(t, "boundary_overlap", got.Reason)
			require.Equal(t, 3, got.Samples)
			require.Equal(t, readings[2].QueryEnded, *got.SampleFrom)
			require.InDelta(t, 125, *got.TotalUSD, 1e-9)
			require.InDelta(t, 100, *got.LowerUSD, 1e-9)
			require.InDelta(t, 175, *got.UpperUSD, 1e-9)
		})
	}
}

func TestEstimateOpenAIQuotaDefersCleanBaseUntilCleanBaseCanPair(t *testing.T) {
	readings := quotaEstimateReadings()[:2]
	readings[1].CostUSD = readings[0].CostUSD + 723.36*.08
	readings[1].Workloads = map[string]float64{"model:standard:price": readings[1].CostUSD}
	old := EstimateOpenAIQuota(readings, readings[1].QueryEnded)
	require.Equal(t, "ready", old.Status)
	require.InDelta(t, 723.36, *old.TotalUSD, 1e-9)

	newStart := readings[1].QueryEnded.Add(time.Hour)
	newReset := newStart.Add(7 * 24 * time.Hour)
	makeSample := func(offset time.Duration, percent, cost float64, reqs, boundary int64, boundaryCost float64) OpenAIQuotaObservation {
		s := readings[1]
		s.PeriodStart, s.ResetAt, s.ResetMarker = newStart, newReset, "cycle_clean_defer"
		s.QueryStarted, s.QueryEnded = newStart.Add(offset), newStart.Add(offset+time.Second)
		s.UsedPercent, s.CostUSD, s.Requests = percent, cost, reqs
		s.Workloads = map[string]float64{"model": cost}
		s.Boundary, s.BoundaryCostUSD = boundary, boundaryCost
		return s
	}

	// 新周期首样本带边界；第二条为干净样本但百分比仍为 0%，此时只能暂存 cleanBase，不能立刻替换原 base。
	s0 := makeSample(0, 0, 0, 1, 1, .10)
	s1 := makeSample(time.Minute, 0, .60, 2, 0, 0)
	s2 := makeSample(2*time.Minute, 1, .60, 2, 1, .08)
	s3 := makeSample(3*time.Minute, 2, 1.30, 3, 0, 0)

	readings = append(readings, s0)
	got := EstimateOpenAIQuota(readings, s0.QueryEnded)
	require.Equal(t, "collecting", got.Status)
	require.True(t, got.Historical)
	require.InDelta(t, 723.36, *got.TotalUSD, 1e-9)

	readings = append(readings, s1)
	got = EstimateOpenAIQuota(readings, s1.QueryEnded)
	require.Equal(t, "collecting", got.Status)
	require.Equal(t, "no_growth", got.Reason)
	require.True(t, got.Historical)
	require.InDelta(t, 723.36, *got.TotalUSD, 1e-9)

	// 第三条百分比涨至 1% 但费用与 s1 持平：必须仍与 s0 配对产出本周期 T=$60，不能因过早切换 cleanBase 而回退旧周期 $723.36。
	readings = append(readings, s2)
	got = EstimateOpenAIQuota(readings, s2.QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.Equal(t, "low_percent_delta", got.Reason)
	require.False(t, got.Historical)
	require.Equal(t, 3, got.Samples)
	require.InDelta(t, 60, *got.TotalUSD, 1e-9)
	require.InDelta(t, 25, *got.LowerUSD, 1e-9)
	require.Nil(t, got.UpperUSD)
	require.Equal(t, s0.QueryEnded, *got.SampleFrom)
	require.Equal(t, s2.QueryEnded, *got.SampleTo)

	// 第四条相对 cleanBase(s1) 同时形成正百分比和正费用增量，此时正式切换至干净基线 s1。
	readings = append(readings, s3)
	got = EstimateOpenAIQuota(readings, s3.QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.Empty(t, got.Reason)
	require.False(t, got.Historical)
	require.Equal(t, 3, got.Samples)
	require.InDelta(t, 35, *got.TotalUSD, 1e-9)
	require.InDelta(t, 70.0/3, *got.LowerUSD, 1e-9)
	require.InDelta(t, 70, *got.UpperUSD, 1e-9)
	require.Equal(t, s1.QueryEnded, *got.SampleFrom)
	require.Equal(t, s3.QueryEnded, *got.SampleTo)
}

func TestEstimateOpenAIQuotaBoundaryConsistency(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*OpenAIQuotaObservation)
	}{
		{"incomplete_increase", func(r *OpenAIQuotaObservation) { r.Incomplete++ }},
		{"incomplete_decrease", func(r *OpenAIQuotaObservation) { r.Incomplete-- }},
		{"cost_regression", func(r *OpenAIQuotaObservation) { r.CostUSD = 102 }},
		{"request_regression", func(r *OpenAIQuotaObservation) { r.Requests = 100 }},
		{"workload_regression", func(r *OpenAIQuotaObservation) { r.Workloads = map[string]float64{"model:standard:price": 102} }},
		{"missing_workload_growth", func(r *OpenAIQuotaObservation) { r.Workloads = map[string]float64{"model:standard:price": 104} }},
	} {
		for _, pair := range [][2]int64{{0, 0}, {0, 1}, {1, 0}, {1, 1}} {
			t.Run(fmt.Sprintf("%s_%d_%d", tc.name, pair[0], pair[1]), func(t *testing.T) {
				readings := quotaEstimateReadings()
				for i := range readings {
					readings[i].Incomplete = 1
					readings[i].Boundary = pair[0]
				}
				readings[2].Boundary = pair[1]
				tc.change(&readings[2])
				got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
				require.Equal(t, "collecting", got.Status)
				require.Equal(t, "incomplete_usage", got.Reason)
				require.True(t, got.Historical)
				require.InDelta(t, 50, *got.TotalUSD, 1e-9)
				require.Equal(t, readings[1].QueryEnded, *got.SampleTo)
			})
		}
	}
}

func TestEstimateOpenAIQuotaRejectsUnusableBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*OpenAIQuotaObservation)
	}{
		{"unknown", "boundary_overlap", func(r *OpenAIQuotaObservation) { r.BoundaryCostUnknown = true }},
		{"pending", "pending_usage", func(r *OpenAIQuotaObservation) { r.Pending = 1 }},
		{"negative", "unverified_observation", func(r *OpenAIQuotaObservation) { r.BoundaryCostUSD = -1 }},
		{"nan", "unverified_observation", func(r *OpenAIQuotaObservation) { r.BoundaryCostUSD = math.NaN() }},
		{"positive_infinity", "unverified_observation", func(r *OpenAIQuotaObservation) { r.BoundaryCostUSD = math.Inf(1) }},
		{"negative_infinity", "unverified_observation", func(r *OpenAIQuotaObservation) { r.BoundaryCostUSD = math.Inf(-1) }},
	} {
		for _, index := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s_at_%d", tc.name, index), func(t *testing.T) {
				readings := quotaEstimateReadings()[:2]
				for i := range readings {
					readings[i].Boundary, readings[i].BoundaryCostUSD = 1, .5
				}
				tc.change(&readings[index])
				got := EstimateOpenAIQuota(readings, readings[1].QueryEnded)
				require.Equal(t, "collecting", got.Status)
				require.Nil(t, got.TotalUSD)
				require.False(t, got.Historical)
				if index == 1 {
					require.Equal(t, tc.reason, got.Reason)
				}
			})
		}
	}
}

func TestEstimateOpenAIQuotaBoundaryIdentityAndWindowChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*OpenAIQuotaObservation)
	}{
		{"identity", func(r *OpenAIQuotaObservation) { r.MemberIdentity = "other" }},
		{"plan", func(r *OpenAIQuotaObservation) { r.Plan = "premium" }},
		{"pool", func(r *OpenAIQuotaObservation) { r.Pool = "spark" }},
		{"window", func(r *OpenAIQuotaObservation) { r.Window = "5h" }},
		{"window_seconds", func(r *OpenAIQuotaObservation) { r.WindowSeconds++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readings := quotaEstimateReadings()
			for i := range readings {
				readings[i].Boundary, readings[i].BoundaryCostUSD = 1, .5
			}
			tc.change(&readings[2])
			got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
			require.Nil(t, got.TotalUSD)
			require.False(t, got.Historical)
			require.Equal(t, "window_changed", got.Reason)
			next := readings[2]
			next.QueryStarted, next.QueryEnded = next.QueryStarted.Add(time.Hour), next.QueryEnded.Add(time.Hour)
			next.UsedPercent += 2
			next.CostUSD += 2
			next.Requests++
			next.Workloads = map[string]float64{"model:standard:price": next.CostUSD}
			got = EstimateOpenAIQuota(append(readings, next), next.QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.Equal(t, 2, got.Samples)
			require.False(t, got.Historical)
			require.InDelta(t, 100, *got.TotalUSD, 1e-9)
			require.Equal(t, readings[2].QueryEnded, *got.SampleFrom)
		})
	}
}

func TestEstimateOpenAIQuotaBoundaryDuplicateAndFutureSamples(t *testing.T) {
	readings := quotaEstimateReadings()[:2]
	for i := range readings {
		readings[i].Boundary, readings[i].BoundaryCostUSD = 1, .5
	}
	duplicate := readings[1]
	duplicate.QueryEnded = duplicate.QueryEnded.Add(-time.Millisecond)
	duplicate.CostUSD = 999
	future := readings[1]
	future.QueryStarted, future.QueryEnded = future.QueryStarted.Add(time.Hour), future.QueryEnded.Add(time.Hour)
	future.CostUSD = 999
	futureDuplicate := readings[1]
	futureDuplicate.QueryEnded = futureDuplicate.QueryEnded.Add(time.Minute)
	futureDuplicate.CostUSD = 999
	input := []OpenAIQuotaObservation{future, duplicate, futureDuplicate, readings[1], readings[0]}
	got := EstimateOpenAIQuota(input, readings[1].QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.Equal(t, 2, got.Samples)
	require.InDelta(t, 50, *got.TotalUSD, 1e-9)
	require.Equal(t, readings[0].QueryEnded, *got.SampleFrom)
	require.Equal(t, readings[1].QueryEnded, *got.SampleTo)
	require.Equal(t, readings[1].QueryEnded, *got.UpdatedAt)
	require.Equal(t, future, input[0])
}
