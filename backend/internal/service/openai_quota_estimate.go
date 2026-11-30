package service

import (
	"math"
	"sort"
	"time"
)

// OpenAIQuotaObservation 将 WHAM 观测与 QueryStarted 前完成的消耗配对，
// QueryEnded 保留查询期间的不确定边界。
type OpenAIQuotaObservation struct {
	MemberIdentity string             `json:"member_identity"`
	Pool           string             `json:"pool"`
	Window         string             `json:"window"`
	Present        bool               `json:"present"`
	QueryStarted   time.Time          `json:"query_started"`
	QueryEnded     time.Time          `json:"query_ended"`
	ResetAt        time.Time          `json:"reset_at"`
	PeriodStart    time.Time          `json:"period_start"`
	WindowSeconds  int                `json:"window_seconds"`
	Plan           string             `json:"plan"`
	ResetMarker    string             `json:"reset_marker"`
	UsedPercent    float64            `json:"used_percent"`
	Verified       bool               `json:"verified"`
	CostUSD        float64            `json:"cost_usd"`
	Requests       int64              `json:"requests"`
	Incomplete     int64              `json:"incomplete"`
	Pending        int64              `json:"pending"`
	Boundary       int64              `json:"boundary"`
	Workloads      map[string]float64 `json:"workloads"`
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
		a.Present && b.Present && a.ResetAt.Equal(b.ResetAt) && a.PeriodStart.Equal(b.PeriodStart) &&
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

func quotaWorkloadEqual(a, b map[string]float64) bool {
	if len(a) != len(b) {
		return false
	}
	// 型号、档位或价格版本改变时分段。同一组模型的自然比例变化
	// 通过可观测子区间的容量变化扩大范围，不要求两分钟的费用占比相等。
	for key := range a {
		if _, ok := b[key]; !ok {
			return false
		}
	}
	return true
}

// EstimateOpenAIQuota 用同段增量估算，中途从 40% 接入不会虚构此前的本站消耗。
// ±1 个百分点覆盖两次整数百分比之差的量化误差，不代表统计置信区间。
func EstimateOpenAIQuota(observations []OpenAIQuotaObservation, now time.Time) *OpenAIQuotaEstimate {
	result := &OpenAIQuotaEstimate{Status: "collecting", Reason: "insufficient_samples"}
	var base, previous, reliable, bandBase *OpenAIQuotaObservation
	var historical *OpenAIQuotaEstimate
	var workload, historicalWorkload map[string]float64
	samples := 0
	type capacityBand struct{ lower, upper float64 }
	var bands []capacityBand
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
			base, reliable, workload, samples = nil, nil, nil, 0
			bandBase, bands = nil, nil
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
			!finiteQuotaNumber(current.CostUSD) || current.CostUSD < 0 || current.Requests < 0 || current.Incomplete < 0 || current.Pending < 0 || current.Boundary < 0:
			reason = "unverified_observation"
		case current.Pending > 0:
			reason = "pending_usage"
		case current.Boundary > 0:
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
				base, reliable, workload, samples = nil, nil, nil, 0
				bandBase, bands = nil, nil
			}
			continue
		}
		var mix map[string]float64
		mixValid := true
		if reliable != nil {
			mix, mixValid = quotaWorkloadDelta(*reliable, current)
		}
		if reliable != nil && (current.Incomplete != reliable.Incomplete || current.CostUSD < reliable.CostUSD || current.Requests < reliable.Requests || !mixValid || current.CostUSD > reliable.CostUSD && len(mix) == 0) {
			base, reliable, workload, samples = nil, nil, nil, 0
			bandBase, bands = nil, nil
			result.Reason = "incomplete_usage"
		}
		if base == nil {
			copy := current
			base, reliable = &copy, &copy
			bandBase, bands = &copy, nil
			samples = 1
			result.Samples = samples
			result.SampleFrom, result.SampleTo = &base.QueryEnded, &current.QueryEnded
			continue
		}
		if len(workload) > 0 && len(mix) > 0 && !quotaWorkloadEqual(workload, mix) {
			base = reliable
			bandBase, bands = reliable, nil
			samples = 1
			result.Reason = "workload_changed"
			historical = nil
		}
		if historical != nil && len(mix) > 0 && !quotaWorkloadEqual(historicalWorkload, mix) {
			historical = nil
			result.Reason = "workload_changed"
		}
		if len(mix) > 0 {
			workload = mix
		}
		reliable = &current
		samples++
		percent, cost := current.UsedPercent-base.UsedPercent, current.CostUSD-base.CostUSD
		result.Samples, result.PercentDelta, result.CostDeltaUSD = samples, percent, cost
		result.SampleFrom, result.SampleTo = &base.QueryEnded, &current.QueryEnded
		if bandBase != nil {
			bandPercent, bandCost := current.UsedPercent-bandBase.UsedPercent, current.CostUSD-bandBase.CostUSD
			if bandPercent >= 5 && bandCost >= 0 {
				bands = append(bands, capacityBand{bandCost * 100 / (bandPercent + 1), bandCost * 100 / (bandPercent - 1)})
				bandBase = &current
			}
		}
		if samples < 3 {
			continue
		}
		if percent <= 0 || cost <= 0 {
			result.Reason = "no_growth"
			continue
		}
		total, lower := cost/percent*100, cost/(percent+1)*100
		if !finiteQuotaNumber(total) || !finiteQuotaNumber(lower) {
			result.Reason = "unverified_observation"
			continue
		}
		var upper *float64
		if percent > 1 {
			value := cost / (percent - 1) * 100
			if finiteQuotaNumber(value) {
				upper = &value
			}
		}
		// 只有子区间与长跨度估计的量化范围不相交，才有足够证据说明
		// 容量随用量结构变化。相交时保留长跨度降低量化误差的好处。
		aggregateLower := lower
		for _, band := range bands {
			if upper != nil && band.lower > *upper || band.upper < aggregateLower {
				lower = math.Min(lower, band.lower)
				if upper != nil {
					*upper = math.Max(*upper, band.upper)
				}
			}
		}
		result.Status, result.Reason = "ready", ""
		if upper == nil {
			result.Reason = "low_percent_delta"
		}
		result.TotalUSD, result.LowerUSD, result.UpperUSD = &total, &lower, upper
		copy := *result
		historical = &copy
		historicalWorkload = workload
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
