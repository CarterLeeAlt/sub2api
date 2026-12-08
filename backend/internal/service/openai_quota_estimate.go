package service

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// OpenAIQuotaObservationResetJitter 容纳 WHAM 整数秒倒计时造成的周期边界抖动。
// 仓储锚定与估算分段共用同一容差。
const OpenAIQuotaObservationResetJitter = 5 * time.Second
const OpenAIQuotaEstimateMinPercentDelta = 3

// OpenAIQuotaObservation 将 WHAM 观测与 QueryStarted 前完成的消耗配对，
// QueryEnded 保留查询期间的不确定边界。
type OpenAIQuotaObservation struct {
	MemberIdentity      string             `json:"member_identity"`
	Pool                string             `json:"pool"`
	Window              string             `json:"window"`
	Present             bool               `json:"present"`
	QueryStarted        time.Time          `json:"query_started"`
	QueryEnded          time.Time          `json:"query_ended"`
	ResetAt             time.Time          `json:"reset_at"`
	ScheduleDrift       bool               `json:"schedule_drift,omitempty"`
	ObservedResetAt     *time.Time         `json:"observed_reset_at,omitempty"`
	PeriodStart         time.Time          `json:"period_start"`
	WindowSeconds       int                `json:"window_seconds"`
	Plan                string             `json:"plan"`
	ResetMarker         string             `json:"reset_marker"`
	UsedPercent         float64            `json:"used_percent"`
	Verified            bool               `json:"verified"`
	CostUSD             float64            `json:"cost_usd"`
	Requests            int64              `json:"requests"`
	Incomplete          int64              `json:"incomplete"`
	Pending             int64              `json:"pending"`
	Boundary            int64              `json:"boundary"`
	BoundaryCostUSD     float64            `json:"boundary_cost_usd"`
	BoundaryCostUnknown bool               `json:"boundary_cost_unknown"`
	Workloads           map[string]float64 `json:"workloads"`
}

type OpenAIQuotaEstimate struct {
	Status             string     `json:"status"`
	Reason             string     `json:"reason"`
	TotalUSD           *float64   `json:"total_usd,omitempty"`
	LowerUSD           *float64   `json:"lower_usd,omitempty"`
	UpperUSD           *float64   `json:"upper_usd,omitempty"`
	Samples            int        `json:"samples"`
	PercentDelta       float64    `json:"percent_delta"`
	CostDeltaUSD       float64    `json:"cost_delta_usd"`
	SampleFrom         *time.Time `json:"sample_from,omitempty"`
	SampleTo           *time.Time `json:"sample_to,omitempty"`
	UpdatedAt          *time.Time `json:"updated_at,omitempty"`
	WindowCostUSD      float64    `json:"window_cost_usd"`
	WindowRequests     int64      `json:"window_requests"`
	IncompleteRequests int64      `json:"incomplete_requests"`
}

func quotaObservationSegmentEqual(a, b OpenAIQuotaObservation) bool {
	return quotaObservationWindowMatches(a, b) && a.ResetAt.Sub(b.ResetAt).Abs() <= OpenAIQuotaObservationResetJitter &&
		quotaObservationPeriodMatches(a, b)
}

func quotaObservationWindowMatches(a, b OpenAIQuotaObservation) bool {
	return a.MemberIdentity == b.MemberIdentity && a.Pool == b.Pool && a.Window == b.Window &&
		a.Present == b.Present && a.WindowSeconds == b.WindowSeconds && a.Plan == b.Plan
}

func quotaObservationMetadataMatches(a, b OpenAIQuotaObservation) bool {
	_, periodA, hasPeriod := strings.Cut(a.ResetMarker, "/")
	return quotaObservationWindowMatches(a, b) && hasPeriod && periodA != "" && a.ResetMarker == b.ResetMarker
}

func quotaObservationPeriodMatches(a, b OpenAIQuotaObservation) bool {
	creditA, periodA, _ := strings.Cut(a.ResetMarker, "/")
	creditB, periodB, _ := strings.Cut(b.ResetMarker, "/")
	if creditA != creditB {
		return false
	}
	if strings.HasPrefix(periodA, a.Window+":reset:") || strings.HasPrefix(periodB, b.Window+":reset:") {
		return a.ResetMarker == b.ResetMarker
	}
	if periodA != "" && a.ResetMarker == b.ResetMarker {
		return true
	}
	return a.PeriodStart.Sub(b.PeriodStart).Abs() <= OpenAIQuotaObservationResetJitter
}

func isIsolatedScheduleDrift(readings []OpenAIQuotaObservation, idx int, anchor OpenAIQuotaObservation) bool {
	if idx <= 0 || idx >= len(readings)-1 {
		return false
	}
	previous, current, next := readings[idx-1], readings[idx], readings[idx+1]
	return !current.ScheduleDrift && !previous.ScheduleDrift && !next.ScheduleDrift &&
		current.Verified && !IsOpenAIQuotaObservationIdleSliding(current) &&
		!quotaObservationSegmentEqual(current, anchor) && quotaObservationMetadataMatches(current, anchor) &&
		previous.Verified && next.Verified && quotaObservationSegmentEqual(previous, anchor) && quotaObservationSegmentEqual(next, anchor) &&
		previous.UsedPercent <= current.UsedPercent && current.UsedPercent <= next.UsedPercent
}

func quotaWorkloadMonotonic(a, b OpenAIQuotaObservation) bool {
	for key, cost := range a.Workloads {
		if b.Workloads[key] < cost-0.00000001 {
			return false
		}
	}
	if b.CostUSD == a.CostUSD {
		return true
	}
	for key, cost := range b.Workloads {
		if cost-a.Workloads[key] > 0.000000005 {
			return true
		}
	}
	return false
}

func quotaObservationQuality(reading OpenAIQuotaObservation) string {
	switch {
	case reading.MemberIdentity == "":
		return "identity_unknown"
	case !reading.Present || !reading.Verified || reading.Plan == "" ||
		(reading.Pool != "main" && reading.Pool != "spark") || (reading.Window != "5h" && reading.Window != "7d") ||
		reading.QueryStarted.IsZero() || reading.QueryEnded.Before(reading.QueryStarted) || reading.WindowSeconds <= 0 ||
		!reading.ResetAt.After(reading.QueryEnded) || reading.PeriodStart.IsZero() || reading.PeriodStart.After(reading.QueryStarted) ||
		!finiteQuotaNumber(reading.UsedPercent) || reading.UsedPercent < 0 || reading.UsedPercent > 100 ||
		!finiteQuotaNumber(reading.CostUSD) || reading.CostUSD < 0 || reading.Requests < 0 || reading.Incomplete < 0 || reading.Pending < 0 || reading.Boundary < 0 ||
		!finiteQuotaNumber(reading.BoundaryCostUSD) || reading.BoundaryCostUSD < 0:
		return "unverified_observation"
	}
	for _, cost := range reading.Workloads {
		if !finiteQuotaNumber(cost) || cost < 0 {
			return "unverified_observation"
		}
	}
	return ""
}

func quotaMedian(values []float64) *float64 {
	slices.Sort(values)
	middle := len(values) / 2
	value := values[middle]
	if len(values)%2 == 0 {
		value = values[middle-1] + (value-values[middle-1])/2
	}
	return &value
}

// EstimateOpenAIQuota uses the median of adjacent, non-overlapping intervals
// from real, unsaturated observations in the active period.
// ±1 个百分点覆盖两次整数百分比之差的量化误差，不代表统计置信区间。
func EstimateOpenAIQuota(observations []OpenAIQuotaObservation, now time.Time) *OpenAIQuotaEstimate {
	result := &OpenAIQuotaEstimate{Status: "collecting", Reason: "insufficient_samples"}
	// 不修改调用方的切片；同一查询起点只接受最新返回的一份观测。
	observations = append([]OpenAIQuotaObservation(nil), observations...)
	sort.SliceStable(observations, func(i, j int) bool {
		if observations[i].QueryStarted.Equal(observations[j].QueryStarted) {
			return observations[i].QueryEnded.After(observations[j].QueryEnded)
		}
		return observations[i].QueryStarted.Before(observations[j].QueryStarted)
	})
	readings := observations[:0]
	for _, reading := range observations {
		if reading.QueryEnded.After(now) {
			continue
		}
		if len(readings) > 0 {
			previous := readings[len(readings)-1]
			if !reading.QueryStarted.After(previous.QueryStarted) || !reading.QueryEnded.After(previous.QueryEnded) {
				continue
			}
		}
		readings = append(readings, reading)
	}
	if len(readings) == 0 {
		return result
	}
	latest := readings[len(readings)-1]
	result.UpdatedAt = &latest.QueryEnded
	if finiteQuotaNumber(latest.CostUSD) {
		result.WindowCostUSD = latest.CostUSD
	}
	result.WindowRequests, result.IncompleteRequests = latest.Requests, latest.Incomplete
	switch {
	case latest.MemberIdentity == "":
		result.Reason = "identity_unknown"
		return result
	case !latest.Present:
		result.Reason = "window_changed"
		return result
	case !latest.ResetAt.IsZero() && !now.Before(latest.ResetAt):
		result.Reason = "window_expired"
		return result
	}

	start := len(readings) - 1
	nextIdx := start
	skippedDrift := map[int]bool{}
	for start > 0 {
		if isIsolatedScheduleDrift(readings, start-1, latest) {
			skippedDrift[start-1] = true
			start--
			continue
		}
		previous, next := readings[start-1], readings[nextIdx]
		if !quotaObservationSegmentEqual(previous, latest) || (previous.Verified && next.Verified && previous.UsedPercent > next.UsedPercent) {
			result.Reason = "window_changed"
			break
		}
		start--
		nextIdx = start
	}

	var base, reliable, ledger *OpenAIQuotaObservation
	var totals, lowers, uppers []float64
	boundaryOverlap := false
	discard := func(reason string) {
		base, reliable, ledger = nil, nil, nil
		totals, lowers, uppers = totals[:0], lowers[:0], uppers[:0]
		boundaryOverlap = false
		result.Reason = reason
		result.Samples, result.PercentDelta, result.CostDeltaUSD = 0, 0, 0
		result.SampleFrom, result.SampleTo = nil, nil
	}
	for i := start; i < len(readings); i++ {
		if skippedDrift[i] {
			base = nil
			continue
		}
		current := &readings[i]
		if reason := quotaObservationQuality(*current); reason != "" {
			discard(reason)
			continue
		}
		if ledger != nil && (current.CostUSD < ledger.CostUSD || current.Requests < ledger.Requests ||
			current.Incomplete < ledger.Incomplete || !quotaWorkloadMonotonic(*ledger, *current)) {
			discard("incomplete_usage")
		}
		ledger = current
		if current.ScheduleDrift {
			base = nil
			if len(totals) == 0 {
				result.Reason = "boundary_overlap"
			}
			continue
		}
		if current.Pending > 0 || current.BoundaryCostUnknown {
			base = nil
			result.Reason = "boundary_overlap"
			if current.Pending > 0 {
				result.Reason = "pending_usage"
			}
			continue
		}
		if current.UsedPercent >= 100 {
			if len(totals) == 0 && reliable != nil && current.Incomplete > reliable.Incomplete {
				result.Reason = "incomplete_usage"
			}
			reliable = current
			base = nil
			continue
		}
		if reliable != nil && current.Incomplete > reliable.Incomplete {
			base = nil
			result.Reason = "incomplete_usage"
		}
		reliable = current
		result.Samples++
		if base == nil {
			base = current
			continue
		}
		percent, cost := current.UsedPercent-base.UsedPercent, current.CostUSD-base.CostUSD
		if percent < OpenAIQuotaEstimateMinPercentDelta {
			result.Reason = "no_growth"
			if percent > 0 {
				result.Reason = "low_percent_delta"
			}
			continue
		}
		if cost+current.BoundaryCostUSD <= 0 {
			discard("incomplete_usage")
			base, reliable, result.Samples = current, current, 1
			continue
		}
		if cost <= 0 {
			result.Reason = "boundary_overlap"
			continue
		}
		total := cost / percent * 100
		lower := math.Max(0, cost-base.BoundaryCostUSD) / (percent + 1) * 100
		upper := (cost + current.BoundaryCostUSD) / (percent - 1) * 100
		if !finiteQuotaNumber(total) || !finiteQuotaNumber(lower) || !finiteQuotaNumber(upper) {
			discard("unverified_observation")
			continue
		}
		totals, lowers, uppers = append(totals, total), append(lowers, lower), append(uppers, upper)
		boundaryOverlap = boundaryOverlap || base.Boundary > 0 || current.Boundary > 0 || base.BoundaryCostUSD > 0 || current.BoundaryCostUSD > 0
		result.Reason = ""
		if result.SampleFrom == nil {
			result.SampleFrom = &base.QueryEnded
		}
		result.SampleTo = &current.QueryEnded
		result.PercentDelta += percent
		result.CostDeltaUSD += cost
		base = current
	}
	if len(totals) > 0 {
		result.Status = "ready"
		result.TotalUSD, result.LowerUSD, result.UpperUSD = quotaMedian(totals), quotaMedian(lowers), quotaMedian(uppers)
		if result.Reason == "no_growth" || result.Reason == "low_percent_delta" {
			result.Reason = ""
		}
		if result.Reason == "" && boundaryOverlap {
			result.Reason = "boundary_overlap"
		}
	}
	if now.Sub(latest.QueryEnded) > 30*time.Minute && (result.Status == "ready" || result.Reason == "insufficient_samples" || result.Reason == "low_percent_delta" || result.Reason == "no_growth") {
		result.Reason = "observation_stale"
	}
	return result
}

func finiteQuotaNumber(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }
