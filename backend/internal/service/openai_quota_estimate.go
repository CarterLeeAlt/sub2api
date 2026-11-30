package service

import (
	"math"
	"sort"
	"time"
)

// OpenAIQuotaObservationResetJitter 容纳 WHAM 整数秒倒计时造成的周期边界抖动。
// 仓储锚定与估算分段共用同一容差。
const OpenAIQuotaObservationResetJitter = 5 * time.Second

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
	Historical         bool       `json:"historical,omitempty"`
}

func quotaObservationSegmentEqual(a, b OpenAIQuotaObservation) bool {
	return a.MemberIdentity == b.MemberIdentity && a.Pool == b.Pool && a.Window == b.Window &&
		a.Present == b.Present && a.ResetAt.Sub(b.ResetAt).Abs() <= OpenAIQuotaObservationResetJitter &&
		a.PeriodStart.Sub(b.PeriodStart).Abs() <= OpenAIQuotaObservationResetJitter &&
		a.WindowSeconds == b.WindowSeconds && a.Plan == b.Plan && a.ResetMarker == b.ResetMarker
}

func quotaWorkloadDelta(a, b OpenAIQuotaObservation) (map[string]float64, bool) {
	mix := make(map[string]float64)
	for key, cost := range a.Workloads {
		if b.Workloads[key] < cost-0.00000001 {
			return nil, false
		}
	}
	for key, cost := range b.Workloads {
		if cost-a.Workloads[key] > 0.000000005 {
			mix[key] = cost - a.Workloads[key]
		}
	}
	return mix, true
}

func setOpenAIQuotaCapacity(result *OpenAIQuotaEstimate, cost, percent, boundaryFrom, boundaryTo float64) bool {
	if cost <= 0 || percent <= 0 {
		return false
	}
	total := cost / percent * 100
	lower := math.Max(0, cost-boundaryFrom) / (percent + 1) * 100
	upperCost := cost + boundaryTo
	if !finiteQuotaNumber(total) || !finiteQuotaNumber(lower) || !finiteQuotaNumber(upperCost) {
		result.Reason = "unverified_observation"
		return false
	}
	var upper *float64
	if percent > 1 {
		value := upperCost / (percent - 1) * 100
		if !finiteQuotaNumber(value) {
			result.Reason = "unverified_observation"
			return false
		}
		upper = &value
	}
	result.Status, result.Reason = "ready", ""
	result.TotalUSD, result.LowerUSD, result.UpperUSD = &total, &lower, upper
	result.PercentDelta, result.CostDeltaUSD = percent, cost
	if boundaryFrom > 0 || boundaryTo > 0 {
		result.Reason = "boundary_overlap"
	}
	if result.UpperUSD == nil {
		result.Reason = "low_percent_delta"
	}
	return true
}

// EstimateOpenAIQuota 只用同周期的真实观测增量估算，优先采用干净基线。
// 已结算边界的金额分别扩展成本差的两端；历史容量只在无法更新时回退。
// ±1 个百分点覆盖两次整数百分比之差的量化误差，不代表统计置信区间。
func EstimateOpenAIQuota(observations []OpenAIQuotaObservation, now time.Time) *OpenAIQuotaEstimate {
	result := &OpenAIQuotaEstimate{Status: "collecting", Reason: "insufficient_samples"}
	var base, cleanBase, previous, reliable *OpenAIQuotaObservation
	var historical *OpenAIQuotaEstimate
	samples := 0
	cleanSamples := 0
	// 不修改调用方的切片；同一查询起点只接受最新返回的一份观测。
	observations = append([]OpenAIQuotaObservation(nil), observations...)
	sort.SliceStable(observations, func(i, j int) bool {
		if observations[i].QueryStarted.Equal(observations[j].QueryStarted) {
			return observations[i].QueryEnded.After(observations[j].QueryEnded)
		}
		return observations[i].QueryStarted.Before(observations[j].QueryStarted)
	})
	for i := range observations {
		current := observations[i]
		if current.QueryEnded.After(now) || previous != nil && (!current.QueryStarted.After(previous.QueryStarted) || !current.QueryEnded.After(previous.QueryEnded)) {
			continue
		}
		result = &OpenAIQuotaEstimate{Status: "collecting", Reason: "insufficient_samples", UpdatedAt: &current.QueryEnded, WindowCostUSD: current.CostUSD, WindowRequests: current.Requests, IncompleteRequests: current.Incomplete}
		if previous != nil && (!quotaObservationSegmentEqual(*previous, current) || current.UsedPercent < previous.UsedPercent) {
			if current.MemberIdentity != previous.MemberIdentity || current.Plan != previous.Plan || current.WindowSeconds != previous.WindowSeconds || current.Pool != previous.Pool || current.Window != previous.Window || !current.Present {
				historical = nil
			}
			base, cleanBase, reliable, samples, cleanSamples = nil, nil, nil, 0, 0
			result.Reason = "window_changed"
		}
		previous = &current
		reason := ""
		switch {
		case current.MemberIdentity == "":
			reason = "identity_unknown"
		case !current.Present || !current.Verified || current.Plan == "" ||
			(current.Pool != "main" && current.Pool != "spark") || (current.Window != "5h" && current.Window != "7d") ||
			current.QueryStarted.IsZero() || current.QueryEnded.Before(current.QueryStarted) || current.WindowSeconds <= 0 ||
			current.ResetAt.IsZero() || !current.ResetAt.After(current.QueryEnded) || current.PeriodStart.IsZero() || current.PeriodStart.After(current.QueryStarted) ||
			!finiteQuotaNumber(current.UsedPercent) || current.UsedPercent < 0 || current.UsedPercent > 100 ||
			!finiteQuotaNumber(current.CostUSD) || current.CostUSD < 0 || current.Requests < 0 || current.Incomplete < 0 || current.Pending < 0 || current.Boundary < 0 ||
			!finiteQuotaNumber(current.BoundaryCostUSD) || current.BoundaryCostUSD < 0:
			reason = "unverified_observation"
		case current.Pending > 0:
			reason = "pending_usage"
		case current.BoundaryCostUnknown:
			reason = "boundary_overlap"
		}
		for _, cost := range current.Workloads {
			if !finiteQuotaNumber(cost) || cost < 0 {
				reason = "unverified_observation"
			}
		}
		if reason != "" {
			result.Reason = reason
			if reason != "pending_usage" && reason != "boundary_overlap" {
				base, cleanBase, reliable, samples, cleanSamples = nil, nil, nil, 0, 0
			}
			continue
		}
		var mix map[string]float64
		mixValid := true
		if reliable != nil {
			mix, mixValid = quotaWorkloadDelta(*reliable, current)
		}
		if reliable != nil && (current.Incomplete != reliable.Incomplete || current.CostUSD < reliable.CostUSD || current.Requests < reliable.Requests || !mixValid || current.CostUSD > reliable.CostUSD && len(mix) == 0) {
			base, cleanBase, reliable, samples, cleanSamples = nil, nil, nil, 0, 0
			result.Reason = "incomplete_usage"
		}
		if base == nil {
			copy := current
			base, reliable = &copy, &copy
			samples = 1
			result.Samples = samples
			result.SampleFrom, result.SampleTo = &base.QueryEnded, &current.QueryEnded
			continue
		}
		unchanged := current.CostUSD == reliable.CostUSD && current.UsedPercent == reliable.UsedPercent
		reliable = &current
		samples++
		if cleanBase != nil {
			cleanSamples++
			// 仅当候选干净基线本身已能形成有效正增量配对时，再正式切换为主基线，
			// 避免过早替换导致本可与原基线配对的新周期增量被吞掉、继续回退旧周期 T。
			if current.UsedPercent > cleanBase.UsedPercent && current.CostUSD > cleanBase.CostUSD {
				base, samples = cleanBase, cleanSamples
				cleanBase, cleanSamples = nil, 0
			}
		} else if base.Boundary > 0 && current.Boundary == 0 {
			copy := current
			cleanBase, cleanSamples = &copy, 1
		}
		percent, cost := current.UsedPercent-base.UsedPercent, current.CostUSD-base.CostUSD
		result.Samples, result.PercentDelta, result.CostDeltaUSD = samples, percent, cost
		result.SampleFrom, result.SampleTo = &base.QueryEnded, &current.QueryEnded
		boundaryFrom, boundaryTo := base.BoundaryCostUSD, current.BoundaryCostUSD
		boundaryPair := base.Boundary > 0 || current.Boundary > 0
		if unchanged || percent <= 0 || cost <= 0 {
			result.Reason = "no_growth"
			continue
		}
		if !setOpenAIQuotaCapacity(result, cost, percent, boundaryFrom, boundaryTo) {
			continue
		}
		if boundaryPair && result.Reason == "" {
			result.Reason = "boundary_overlap"
		}
		copy := *result
		historical = &copy
	}
	if previous != nil && (now.Sub(previous.QueryEnded) > 30*time.Minute || !now.Before(previous.ResetAt)) {
		result.Status, result.Reason = "collecting", "observation_stale"
	}
	if result.Status != "ready" {
		result.Status = "collecting"
		result.TotalUSD, result.LowerUSD, result.UpperUSD = nil, nil, nil
		if historical != nil {
			result.TotalUSD, result.LowerUSD, result.UpperUSD = historical.TotalUSD, historical.LowerUSD, historical.UpperUSD
			result.SampleFrom, result.SampleTo = historical.SampleFrom, historical.SampleTo
			result.Samples, result.PercentDelta, result.CostDeltaUSD = historical.Samples, historical.PercentDelta, historical.CostDeltaUSD
			result.Historical = true
		}
	}
	return result
}

func finiteQuotaNumber(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }
