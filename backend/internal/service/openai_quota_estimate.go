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

func setOpenAIQuotaCapacity(result *OpenAIQuotaEstimate, cost, percent float64) bool {
	if cost <= 0 || percent <= 0 {
		return false
	}
	total, lower := cost/percent*100, cost/(percent+1)*100
	if !finiteQuotaNumber(total) || !finiteQuotaNumber(lower) {
		result.Reason = "unverified_observation"
		return false
	}
	result.Status, result.Reason = "ready", ""
	result.TotalUSD, result.LowerUSD = &total, &lower
	result.PercentDelta, result.CostDeltaUSD = percent, cost
	if percent > 1 {
		upper := cost / (percent - 1) * 100
		if finiteQuotaNumber(upper) {
			result.UpperUSD = &upper
		}
	}
	if result.UpperUSD == nil {
		result.Reason = "low_percent_delta"
	}
	return true
}

// EstimateOpenAIQuota 优先用同段增量估算；只有累计时给出初估，随后用有效增量修正。
// ±1 个百分点覆盖两次整数百分比之差的量化误差，不代表统计置信区间。
func EstimateOpenAIQuota(observations []OpenAIQuotaObservation, now time.Time) *OpenAIQuotaEstimate {
	result := &OpenAIQuotaEstimate{Status: "collecting", Reason: "insufficient_samples"}
	var base, previous, reliable, bandBase *OpenAIQuotaObservation
	var historical *OpenAIQuotaEstimate
	samples := 0
	hasPreexistingUsage := false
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
			base, reliable, samples = nil, nil, 0
			bandBase, bands = nil, nil
			hasPreexistingUsage = false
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
				base, reliable, samples = nil, nil, 0
				bandBase, bands = nil, nil
				hasPreexistingUsage = false
			} else if reason == "boundary_overlap" && base != nil &&
				current.Incomplete == base.Incomplete &&
				current.CostUSD >= base.CostUSD && current.Requests >= base.Requests {
				// 持续并发流量下已有干净基线且累计百分比增量 >= 3% 时，允许用当前增量动态刷新，
				// 不覆写 base/reliable/bands，待下一次 boundary==0 干净采样自动精确校准。
				percent, cost := current.UsedPercent-base.UsedPercent, current.CostUSD-base.CostUSD
				if percent >= 3 && cost > 0 && setOpenAIQuotaCapacity(result, cost, percent) {
					result.Reason = reason
					result.Samples = samples + 1
					result.SampleFrom, result.SampleTo = &base.QueryEnded, &current.QueryEnded
				}
			} else if historical == nil && !hasPreexistingUsage && setOpenAIQuotaCapacity(result, current.CostUSD, current.UsedPercent) {
				// 边界不确定的观测不参与配对，但无已知存量缺口时仍可给出带提示的初估。
				result.Reason = reason
				result.SampleFrom, result.SampleTo = &current.QueryEnded, &current.QueryEnded
				copy := *result
				historical = &copy
			}
			continue
		}
		var mix map[string]float64
		mixValid := true
		if reliable != nil {
			mix, mixValid = quotaWorkloadDelta(*reliable, current)
		}
		if reliable != nil && (current.Incomplete != reliable.Incomplete || current.CostUSD < reliable.CostUSD || current.Requests < reliable.Requests || !mixValid || current.CostUSD > reliable.CostUSD && len(mix) == 0) {
			base, reliable, samples = nil, nil, 0
			bandBase, bands = nil, nil
			result.Reason = "incomplete_usage"
		}
		if base == nil {
			copy := current
			base, reliable = &copy, &copy
			bandBase, bands = &copy, nil
			samples = 1
			if current.UsedPercent > 0 && current.CostUSD == 0 {
				hasPreexistingUsage = true
			}
			result.Samples = samples
			result.SampleFrom, result.SampleTo = &base.QueryEnded, &current.QueryEnded
			if historical == nil && !hasPreexistingUsage && result.Reason != "incomplete_usage" && setOpenAIQuotaCapacity(result, current.CostUSD, current.UsedPercent) {
				result.Reason = "initial_estimate"
				copy := *result
				historical = &copy
			}
			continue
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
		if percent <= 0 || cost <= 0 {
			result.Reason = "no_growth"
			if historical == nil && !hasPreexistingUsage && setOpenAIQuotaCapacity(result, current.CostUSD, current.UsedPercent) {
				result.Reason = "initial_estimate"
				result.SampleFrom = &current.QueryEnded
				copy := *result
				historical = &copy
			}
			continue
		}
		if !setOpenAIQuotaCapacity(result, cost, percent) {
			continue
		}
		// 只有子区间与长跨度估计的量化范围不相交，才有足够证据说明
		// 容量随用量结构变化。相交时保留长跨度降低量化误差的好处。
		aggregateLower, upper := *result.LowerUSD, result.UpperUSD
		for _, band := range bands {
			if upper != nil && band.lower > *upper || band.upper < aggregateLower {
				*result.LowerUSD = math.Min(*result.LowerUSD, band.lower)
				if upper != nil {
					*upper = math.Max(*upper, band.upper)
				}
			}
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
