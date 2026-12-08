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

func quotaEstimateReadings(percents, costs []float64) []OpenAIQuotaObservation {
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	readings := make([]OpenAIQuotaObservation, len(percents))
	for i, used := range percents {
		at := start.Add(time.Duration(i) * time.Minute)
		readings[i] = OpenAIQuotaObservation{MemberIdentity: "member", Pool: "main", Window: "7d", Present: true, Verified: true,
			QueryStarted: at, QueryEnded: at.Add(time.Second), PeriodStart: start.Add(-2 * 24 * time.Hour), ResetAt: start.Add(5 * 24 * time.Hour),
			WindowSeconds: 604800, Plan: "business", UsedPercent: used, CostUSD: costs[i], Requests: int64(i + 100), Workloads: map[string]float64{"model:standard:price": costs[i]},
			ResetMarker: "/7d:2026-11-28T00:00:00Z"}
	}
	return readings
}

func requireQuotaCollecting(t *testing.T, estimate *OpenAIQuotaEstimate, reason string) {
	t.Helper()
	require.Equal(t, "collecting", estimate.Status)
	require.Equal(t, reason, estimate.Reason)
	require.Nil(t, estimate.TotalUSD)
	require.Nil(t, estimate.LowerUSD)
	require.Nil(t, estimate.UpperUSD)
}

func TestOpenAIQuotaEstimateMinimumPercentDelta(t *testing.T) {
	for _, window := range []string{"5h", "7d"} {
		t.Run(window, func(t *testing.T) {
			readings := quotaEstimateReadings([]float64{40, 42, 43}, []float64{100, 101, 101.5})
			for i := range readings {
				readings[i].Window = window
				readings[i].ResetMarker = "/" + window + ":2026-11-28T00:00:00Z"
			}
			requireQuotaCollecting(t, EstimateOpenAIQuota(readings[:1], readings[0].QueryEnded), "insufficient_samples")
			requireQuotaCollecting(t, EstimateOpenAIQuota(readings[:2], readings[1].QueryEnded), "low_percent_delta")
			got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.InDelta(t, 50, *got.TotalUSD, 1e-9)
			require.InDelta(t, 37.5, *got.LowerUSD, 1e-9)
			require.InDelta(t, 75, *got.UpperUSD, 1e-9)
			require.Equal(t, 3.0, got.PercentDelta)
			require.Equal(t, 1.5, got.CostDeltaUSD)
			require.Equal(t, 3, got.Samples)
		})
	}
}

func TestOpenAIQuotaEstimateMedianAndSaturation(t *testing.T) {
	readings := quotaEstimateReadings([]float64{89, 92, 95, 98, 100, 100}, []float64{100, 101.5, 113.5, 115, 124, 125})
	even := EstimateOpenAIQuota(readings[:3], readings[2].QueryEnded)
	require.InDelta(t, 225, *even.TotalUSD, 1e-9)
	for n := 4; n <= len(readings); n++ {
		got := EstimateOpenAIQuota(readings[:n], readings[n-1].QueryEnded)
		require.Equal(t, "ready", got.Status)
		require.InDelta(t, 50, *got.TotalUSD, 1e-9)
		require.InDelta(t, 37.5, *got.LowerUSD, 1e-9)
		require.InDelta(t, 75, *got.UpperUSD, 1e-9)
		require.Equal(t, 9.0, got.PercentDelta)
		require.Equal(t, 15.0, got.CostDeltaUSD)
		require.Equal(t, 4, got.Samples)
		require.Equal(t, readings[0].QueryEnded, *got.SampleFrom)
		require.Equal(t, readings[3].QueryEnded, *got.SampleTo)
	}
	// A post-saturation incomplete call must not wipe already established unsaturated chunks.
	saturatedGap := append([]OpenAIQuotaObservation(nil), readings[:5]...)
	saturatedGap[4].Incomplete = 1
	gotGap := EstimateOpenAIQuota(saturatedGap, saturatedGap[4].QueryEnded)
	require.Equal(t, "ready", gotGap.Status)
	require.InDelta(t, 50, *gotGap.TotalUSD, 1e-9)
	require.Equal(t, int64(1), gotGap.IncompleteRequests)
	// Ledger rollback at 100% still invalidates, even after a pending 100% observation.
	saturatedRollback := append([]OpenAIQuotaObservation(nil), readings[:5]...)
	saturatedRollback[4].CostUSD = saturatedRollback[3].CostUSD - 1
	requireQuotaCollecting(t, EstimateOpenAIQuota(saturatedRollback, saturatedRollback[4].QueryEnded), "incomplete_usage")
	saturatedPendingRollback := append([]OpenAIQuotaObservation(nil), readings[:6]...)
	saturatedPendingRollback[4].Pending = 1
	saturatedPendingRollback[4].CostUSD = 130
	saturatedPendingRollback[4].Workloads = map[string]float64{"model:standard:price": 130}
	saturatedPendingRollback[5].CostUSD = 125
	saturatedPendingRollback[5].Workloads = map[string]float64{"model:standard:price": 125}
	requireQuotaCollecting(t, EstimateOpenAIQuota(saturatedPendingRollback, saturatedPendingRollback[5].QueryEnded), "incomplete_usage")
	firstSaturated := quotaEstimateReadings([]float64{97, 100, 100}, []float64{100, 110, 120})
	requireQuotaCollecting(t, EstimateOpenAIQuota(firstSaturated, firstSaturated[2].QueryEnded), "insufficient_samples")
}

func TestOpenAIQuotaEstimateCurrentPeriodAndFreshness(t *testing.T) {
	for _, test := range []struct {
		name   string
		reason string
		change func(*OpenAIQuotaObservation)
	}{
		{"same schedule reset", "window_changed", func(r *OpenAIQuotaObservation) { r.ResetMarker = "/7d:reset:2026-11-30T00:02:01Z" }},
		{"rollover", "window_changed", func(r *OpenAIQuotaObservation) { r.ResetAt = r.ResetAt.Add(time.Hour) }},
		{"tier switch", "window_changed", func(r *OpenAIQuotaObservation) { r.Plan = "pro" }},
		{"window length", "window_changed", func(r *OpenAIQuotaObservation) { r.WindowSeconds++ }},
		{"usage rollback", "window_changed", func(r *OpenAIQuotaObservation) { r.UsedPercent = 0 }},
		{"window absent", "window_changed", func(r *OpenAIQuotaObservation) { r.Present = false }},
		{"spark", "window_changed", func(r *OpenAIQuotaObservation) { r.Pool = "spark" }},
		{"different member", "window_changed", func(r *OpenAIQuotaObservation) { r.MemberIdentity = "other" }},
		{"unknown member", "identity_unknown", func(r *OpenAIQuotaObservation) { r.MemberIdentity = "" }},
		{"unverified identity", "unverified_observation", func(r *OpenAIQuotaObservation) { r.Verified = false }},
	} {
		t.Run(test.name, func(t *testing.T) {
			readings := quotaEstimateReadings([]float64{40, 44, 45}, []float64{100, 102, 103})
			test.change(&readings[2])
			requireQuotaCollecting(t, EstimateOpenAIQuota(readings, readings[2].QueryEnded), test.reason)
		})
	}
	readings := quotaEstimateReadings([]float64{40, 44, 44}, []float64{100, 102, 102})
	latest := readings[2]
	for _, age := range []time.Duration{0, 30 * time.Minute, 30*time.Minute + time.Second} {
		got := EstimateOpenAIQuota(readings, latest.QueryEnded.Add(age))
		require.Equal(t, "ready", got.Status)
		require.InDelta(t, 50, *got.TotalUSD, 1e-9)
		require.Equal(t, readings[1].QueryEnded, *got.SampleTo)
		if age > 30*time.Minute {
			require.Equal(t, "observation_stale", got.Reason)
		} else {
			require.Empty(t, got.Reason)
		}
	}
	requireQuotaCollecting(t, EstimateOpenAIQuota(readings, latest.ResetAt), "window_expired")
}

func TestOpenAIQuotaEstimateRejectsLedgerDiscontinuity(t *testing.T) {
	for _, test := range []struct {
		name   string
		reason string
		change func(*OpenAIQuotaObservation)
	}{
		{"regressed cost", "incomplete_usage", func(r *OpenAIQuotaObservation) { r.CostUSD = 99 }},
		{"regressed requests", "incomplete_usage", func(r *OpenAIQuotaObservation) { r.Requests = 0 }},
		{"regressed workload", "incomplete_usage", func(r *OpenAIQuotaObservation) { r.Workloads = nil }},
		{"unmetered growth", "incomplete_usage", func(r *OpenAIQuotaObservation) {
			r.CostUSD = 102
			r.Workloads = map[string]float64{"model:standard:price": 102}
		}},
		{"bad percentage", "unverified_observation", func(r *OpenAIQuotaObservation) { r.UsedPercent = math.NaN() }},
		{"bad workload", "unverified_observation", func(r *OpenAIQuotaObservation) { r.Workloads["model:standard:price"] = math.Inf(1) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			readings := quotaEstimateReadings([]float64{40, 44, 48}, []float64{100, 102, 104})
			test.change(&readings[2])
			requireQuotaCollecting(t, EstimateOpenAIQuota(readings, readings[2].QueryEnded), test.reason)
		})
	}
	t.Run("regressed incomplete", func(t *testing.T) {
		for _, used := range []float64{48, 100} {
			readings := quotaEstimateReadings([]float64{40, 44, used}, []float64{100, 102, 104})
			readings[0].Incomplete, readings[1].Incomplete = 1, 1
			got := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
			requireQuotaCollecting(t, got, "incomplete_usage")
			require.Zero(t, got.IncompleteRequests)
		}
	})
}

func TestOpenAIQuotaEstimatePreservesEstablishedChunksAcrossIncompleteGap(t *testing.T) {
	t.Run("pairs resume at the new baseline", func(t *testing.T) {
		readings := quotaEstimateReadings([]float64{40, 44, 65, 69}, []float64{100, 102, 110, 114})
		readings[2].Incomplete, readings[3].Incomplete = 1, 1
		atGap := EstimateOpenAIQuota(readings, readings[2].QueryEnded)
		require.Equal(t, "ready", atGap.Status)
		require.Equal(t, "incomplete_usage", atGap.Reason)
		require.NotNil(t, atGap.TotalUSD)
		require.InDelta(t, 50, *atGap.TotalUSD, 1e-9)
		require.Equal(t, 3, atGap.Samples)
		require.Equal(t, readings[1].QueryEnded, *atGap.SampleTo)

		got := EstimateOpenAIQuota(readings, readings[3].QueryEnded)
		require.Equal(t, "ready", got.Status)
		require.Empty(t, got.Reason)
		require.NotNil(t, got.TotalUSD)
		require.NotNil(t, got.LowerUSD)
		require.NotNil(t, got.UpperUSD)
		require.InDelta(t, 75, *got.TotalUSD, 1e-9)
		require.InDelta(t, 60, *got.LowerUSD, 1e-9)
		require.InDelta(t, 100, *got.UpperUSD, 1e-9)
		require.Equal(t, 8.0, got.PercentDelta)
		require.Equal(t, 6.0, got.CostDeltaUSD)
		require.Equal(t, readings[0].QueryEnded, *got.SampleFrom)
		require.Equal(t, readings[3].QueryEnded, *got.SampleTo)
	})
	t.Run("97 percent gap through saturation", func(t *testing.T) {
		readings := quotaEstimateReadings([]float64{89, 93, 97, 99, 100}, []float64{100, 102, 110, 111, 112})
		for i := 2; i < len(readings); i++ {
			readings[i].Incomplete = 1
			got := EstimateOpenAIQuota(readings, readings[i].QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.NotNil(t, got.TotalUSD)
			require.InDelta(t, 50, *got.TotalUSD, 1e-9)
			require.Equal(t, int64(1), got.IncompleteRequests)
			require.Equal(t, readings[1].QueryEnded, *got.SampleTo)
		}
	})
	t.Run("gap before the first qualifying pair", func(t *testing.T) {
		readings := quotaEstimateReadings([]float64{40, 42, 50}, []float64{100, 101, 105})
		readings[2].Incomplete = 1
		requireQuotaCollecting(t, EstimateOpenAIQuota(readings, readings[2].QueryEnded), "incomplete_usage")
	})
	t.Run("gap at first saturation before any qualifying pair", func(t *testing.T) {
		readings := quotaEstimateReadings([]float64{40, 42, 100}, []float64{100, 101, 110})
		readings[2].Incomplete = 1
		requireQuotaCollecting(t, EstimateOpenAIQuota(readings, readings[2].QueryEnded), "incomplete_usage")
	})
}

func TestEstimateOpenAIQuotaScheduleDriftAndIsolatedLegacyRow(t *testing.T) {
	for _, drift := range []time.Duration{7 * time.Second, 6 * time.Second} {
		t.Run(drift.String(), func(t *testing.T) {
			readings := quotaEstimateReadings([]float64{30, 34, 37, 39, 43}, []float64{100, 102, 101, 105, 109})
			at := time.Date(2026, 11, 30, 6, 59, 39, 0, time.FixedZone("SGT", 8*60*60))
			for i, offset := range []time.Duration{-time.Minute, 0, 72 * time.Second, 135 * time.Second, 3 * time.Minute} {
				readings[i].QueryEnded = at.Add(offset)
				readings[i].QueryStarted = readings[i].QueryEnded.Add(-time.Second)
			}
			readings[2].ResetAt = readings[2].ResetAt.Add(drift)
			readings[2].PeriodStart = readings[2].PeriodStart.Add(drift)
			readings[2].Requests = readings[1].Requests - 1
			got := EstimateOpenAIQuota(readings, readings[4].QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.NotNil(t, got.TotalUSD)
			require.InDelta(t, 75, *got.TotalUSD, 1e-9)
			require.Equal(t, 4, got.Samples)
			require.Equal(t, 8.0, got.PercentDelta)
			require.Equal(t, 6.0, got.CostDeltaUSD)
			require.Equal(t, readings[0].QueryEnded, *got.SampleFrom)
			require.Equal(t, readings[4].QueryEnded, *got.SampleTo)
			requireQuotaCollecting(t, EstimateOpenAIQuota(readings[:3], readings[2].QueryEnded), "window_changed")
		})
	}

	t.Run("aligned drift never participates in pairs", func(t *testing.T) {
		readings := quotaEstimateReadings([]float64{30, 34, 37, 41, 45}, []float64{100, 102, 108, 109, 113})
		rawReset := readings[2].ResetAt.Add(7 * time.Second)
		readings[2].ScheduleDrift, readings[2].ObservedResetAt = true, &rawReset
		for n := 3; n <= len(readings); n++ {
			got := EstimateOpenAIQuota(readings[:n], readings[n-1].QueryEnded)
			require.Equal(t, "ready", got.Status)
			require.NotNil(t, got.TotalUSD)
			if n < len(readings) {
				require.InDelta(t, 50, *got.TotalUSD, 1e-9)
				require.Equal(t, readings[1].QueryEnded, *got.SampleTo)
			} else {
				require.InDelta(t, 75, *got.TotalUSD, 1e-9)
				require.Equal(t, 8.0, got.PercentDelta)
			}
		}
		readings[2].Verified = false
		requireQuotaCollecting(t, EstimateOpenAIQuota(readings, readings[2].QueryEnded), "unverified_observation")
		readings[2].Verified = true
		requireQuotaCollecting(t, EstimateOpenAIQuota(readings[2:3], readings[2].QueryEnded), "boundary_overlap")
		readings[3].CostUSD = 107
		requireQuotaCollecting(t, EstimateOpenAIQuota(readings, readings[3].QueryEnded), "incomplete_usage")
	})

	for _, test := range []struct {
		name   string
		change func([]OpenAIQuotaObservation)
	}{
		{"consecutive drift", func(r []OpenAIQuotaObservation) { r[1].ResetAt = r[2].ResetAt }},
		{"unverified drift", func(r []OpenAIQuotaObservation) { r[2].Verified = false }},
		{"unverified neighbor", func(r []OpenAIQuotaObservation) { r[1].Verified = false }},
		{"zeroed usage", func(r []OpenAIQuotaObservation) { r[2].UsedPercent = 0 }},
		{"usage above next reading", func(r []OpenAIQuotaObservation) { r[2].UsedPercent = 40 }},
		{"missing period ID", func(r []OpenAIQuotaObservation) { r[2].ResetMarker = "/" }},
		{"different period ID", func(r []OpenAIQuotaObservation) { r[2].ResetMarker = "/7d:reset:2026-11-30T00:02:01Z" }},
		{"different credit marker", func(r []OpenAIQuotaObservation) { r[2].ResetMarker = "2026-11-29T00:00:00Z" + r[2].ResetMarker }},
		{"idle sliding", func(r []OpenAIQuotaObservation) {
			r[0].UsedPercent, r[1].UsedPercent, r[2].UsedPercent = 0, 0, 0
			r[2].ResetAt = r[2].QueryEnded.Add(7 * 24 * time.Hour)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			readings := quotaEstimateReadings([]float64{30, 34, 37, 39}, []float64{100, 102, 103, 105})
			readings[2].ResetAt = readings[2].ResetAt.Add(7 * time.Second)
			test.change(readings)
			got := EstimateOpenAIQuota(readings, readings[3].QueryEnded)
			requireQuotaCollecting(t, got, "window_changed")
			require.Equal(t, 1, got.Samples)
		})
	}
}

func TestOpenAIQuotaEstimateStablePeriodAndUniqueQuery(t *testing.T) {
	readings := quotaEstimateReadings([]float64{40, 44, 48}, []float64{100, 102, 104})
	readings[1].PeriodStart = readings[1].PeriodStart.Add(time.Minute)
	readings[1].ResetAt = readings[1].ResetAt.Add(time.Second)
	duplicate := readings[1]
	duplicate.QueryEnded = duplicate.QueryStarted
	duplicate.Verified = false
	got := EstimateOpenAIQuota([]OpenAIQuotaObservation{readings[2], duplicate, readings[1], readings[0]}, readings[1].QueryEnded)
	require.Equal(t, "ready", got.Status)
	require.Equal(t, 2, got.Samples)
	require.InDelta(t, 50, *got.TotalUSD, 1e-9)
}

func TestEstimateOpenAIQuotaDriftIsNotEvidenceForIsolatedSchedule(t *testing.T) {
	for _, driftIndex := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("drift at sample %d", driftIndex+1), func(t *testing.T) {
			readings := quotaEstimateReadings([]float64{30, 34, 36, 39}, []float64{100, 102, 103, 105})
			earlierReset := readings[2].ResetAt.Add(-7 * time.Second)
			readings[2].ResetAt = earlierReset
			readings[driftIndex].ScheduleDrift = true
			readings[driftIndex].ObservedResetAt = &earlierReset

			require.False(t, isIsolatedScheduleDrift(readings, 2, readings[3]))
			got := EstimateOpenAIQuota(readings, readings[3].QueryEnded)
			if driftIndex == 3 {
				requireQuotaCollecting(t, got, "boundary_overlap")
				require.Zero(t, got.Samples)
				return
			}
			requireQuotaCollecting(t, got, "window_changed")
			require.Equal(t, 1, got.Samples)
		})
	}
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
	require.False(t, readings[0].Verified)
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
	require.Equal(t, started, readings[0].PeriodStart)
	updates["codex_wham_5h_reset_at"] = reset.Add(6 * time.Second).Format(time.RFC3339Nano)
	require.False(t, BuildOpenAIQuotaObservations(account, updates)[0].Verified)
}

func TestBuildOpenAIQuotaObservationsScheduleDrift(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	started := start.Add(2 * time.Minute)
	ended := started.Add(8 * time.Second)
	for i, window := range []struct {
		name, startKey, endKey string
		duration, drift        time.Duration
	}{
		{"5h", OpenAIFiveHourPeriodStartKey, OpenAIFiveHourPeriodEndKey, 5 * time.Hour, 7 * time.Second},
		{"7d", OpenAIWeeklyPeriodStartKey, OpenAIWeeklyPeriodEndKey, 7 * 24 * time.Hour, 6 * time.Second},
	} {
		for _, pool := range []string{"main", "spark"} {
			t.Run(window.name+"/"+pool, func(t *testing.T) {
				end := start.Add(window.duration)
				rawReset := end.Add(window.drift)
				prefix := "codex_wham_" + window.name + "_"
				updates := map[string]any{
					"codex_wham_query_started_at": started.Format(time.RFC3339Nano), "codex_wham_usage_updated_at": ended.Format(time.RFC3339Nano),
					"codex_wham_pool": pool, "codex_wham_plan_type": "business", "codex_wham_workspace_matched": true, "codex_wham_member_matched": true,
					prefix + "window_present": true, prefix + "window_seconds": int(window.duration.Seconds()), prefix + "used_percent": 40.0,
					prefix + "reset_at": rawReset.Format(time.RFC3339Nano), prefix + "reported_reset_at": int(rawReset.Unix()),
					window.startKey: start.Format(time.RFC3339Nano), window.endKey: end.Format(time.RFC3339Nano),
				}
				reading := BuildOpenAIQuotaObservations(account, updates)[i]
				require.True(t, reading.Verified)
				require.True(t, reading.ScheduleDrift)
				require.Equal(t, &rawReset, reading.ObservedResetAt)
				require.Equal(t, start, reading.PeriodStart)
				require.Equal(t, end, reading.ResetAt)
				require.Equal(t, rawReset.Format(time.RFC3339Nano), updates[prefix+"reset_at"])

				updates[prefix+"reported_reset_at"] = 0
				reading = BuildOpenAIQuotaObservations(account, updates)[i]
				require.False(t, reading.Verified)
				require.False(t, reading.ScheduleDrift)
				require.Nil(t, reading.ObservedResetAt)
				updates[prefix+"reported_reset_at"] = int(rawReset.Unix())

				// The same snapshot can be within tolerance of another account's saved end.
				updates[window.endKey] = rawReset.Add(-OpenAIQuotaObservationResetJitter).Format(time.RFC3339Nano)
				reading = BuildOpenAIQuotaObservations(account, updates)[i]
				require.True(t, reading.Verified)
				require.False(t, reading.ScheduleDrift)
				require.Nil(t, reading.ObservedResetAt)
				require.Equal(t, rawReset, reading.ResetAt)
				updates[window.endKey] = end.Format(time.RFC3339Nano)

				floor := start.Add(time.Second)
				updates[OpenAIIdentityBoundAtKey] = floor.Format(time.RFC3339Nano)
				reading = BuildOpenAIQuotaObservations(account, updates)[i]
				require.True(t, reading.ScheduleDrift)
				require.Equal(t, floor, reading.PeriodStart)
				delete(updates, OpenAIIdentityBoundAtKey)

				updates[window.startKey] = start.Add(window.drift).Format(time.RFC3339Nano)
				updates[window.endKey] = rawReset.Format(time.RFC3339Nano)
				reading = BuildOpenAIQuotaObservations(account, updates)[i]
				require.True(t, reading.Verified)
				require.False(t, reading.ScheduleDrift)
				require.Nil(t, reading.ObservedResetAt)
				require.Equal(t, start.Add(window.drift), reading.PeriodStart)
				require.Equal(t, rawReset, reading.ResetAt)

				idleReset := started.Add(window.duration)
				updates[prefix+"used_percent"] = 0.0
				updates[prefix+"reset_at"] = idleReset.Format(time.RFC3339Nano)
				updates[prefix+"reported_reset_at"] = int(idleReset.Unix())
				reading = BuildOpenAIQuotaObservations(account, updates)[i]
				require.True(t, reading.Verified)
				require.True(t, IsOpenAIQuotaObservationIdleSliding(reading))
				require.False(t, reading.ScheduleDrift)
				require.Nil(t, reading.ObservedResetAt)
				require.Equal(t, idleReset, reading.ResetAt)
			})
		}
	}
}

func TestOpenAIQuotaWindowMissingPercentDoesNotRecordZero(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "workspace", "chatgpt_user_id": "member"}}
	started := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	matched := true
	for _, test := range []struct {
		name, usedJSON string
		known          bool
	}{
		{"missing", "", false}, {"null", `,"used_percent":null`, false}, {"zero", `,"used_percent":0`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var usage OpenAIQuotaUsage
			body := fmt.Sprintf(`{"plan_type":"team","rate_limit":{"primary_window":{"limit_window_seconds":18000,"reset_at":%d%s},"secondary_window":{"limit_window_seconds":604800,"reset_at":%d,"used_percent":42}}}`,
				started.Add(5*time.Hour).Unix(), test.usedJSON, started.Add(7*24*time.Hour).Unix())
			require.NoError(t, json.Unmarshal([]byte(body), &usage))
			usage.windowsQueryStartedAt = started
			usage.workspaceMatched, usage.memberMatched = &matched, &matched
			updates := buildCodexWhamWindowExtraUpdates(&usage, started.Add(time.Second), false)
			require.Equal(t, !test.known, usage.RateLimit.PrimaryWindow.usedPercentMissing)
			require.Equal(t, true, updates[codexWham5hWindowPresentKey])
			used, known := resolveAccountExtraNumber(updates, codexWham5hUsedPercentKey)
			require.Equal(t, test.known, known)
			if known {
				require.Zero(t, used)
			} else {
				require.Nil(t, updates[codexWham5hUsedPercentKey])
			}
			observations := BuildOpenAIQuotaObservations(account, updates)
			require.Equal(t, test.known, observations[0].Verified)
			require.True(t, observations[1].Verified)
			require.Equal(t, 42.0, observations[1].UsedPercent)
		})
	}
}

func TestCodexWindowStatsStartResetJitterBuffer(t *testing.T) {
	now := time.Date(2026, 11, 30, 17, 0, 0, 0, time.UTC)
	reset := now.Add(4 * time.Hour)
	idle := codexFiveHourStatsStart(nil, &UsageProgress{Utilization: 0, ResetsAt: &reset}, now)
	require.Equal(t, reset.Add(-5*time.Hour), idle)
	active := codexFiveHourStatsStart(nil, &UsageProgress{Utilization: 12, ResetsAt: &reset}, now)
	require.Equal(t, reset.Add(-5*time.Hour-OpenAIQuotaObservationResetJitter), active)
}
