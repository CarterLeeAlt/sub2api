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
		{"incomplete count", "incomplete_usage", func(r *OpenAIQuotaObservation) { r.Incomplete++ }},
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
