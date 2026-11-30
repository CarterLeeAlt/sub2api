package service

import (
	"context"
	"strings"
	"time"
)

type openAIQuotaEstimateReader interface {
	GetOpenAIQuotaEstimates(context.Context, string, string, time.Time) (map[string]*OpenAIQuotaEstimate, error)
}

// BuildOpenAIQuotaObservations 只接收带查询起止时间的 WHAM 观测；
// 响应头不能提供查询区间，也不能决定窗口是否存在。
func BuildOpenAIQuotaObservations(identity *Account, updates map[string]any) []OpenAIQuotaObservation {
	member := OpenAIConsumptionIdentity(identity)
	started := parseSchedulingResetAt(updates["codex_wham_query_started_at"])
	ended := parseSchedulingResetAt(updates[codexWhamUsageUpdatedAtKey])
	if member == "" || started == nil || ended == nil || ended.Before(*started) {
		return nil
	}
	pool, _ := updates["codex_wham_pool"].(string)
	if pool != "main" && pool != "spark" {
		return nil
	}
	plan, _ := updates["codex_wham_plan_type"].(string)
	redeemed, _ := updates["codex_wham_credit_redeemed_at"].(string)
	var observations []OpenAIQuotaObservation
	for _, window := range []string{"5h", "7d"} {
		prefix := "codex_wham_" + window + "_"
		present, _ := updates[prefix+"window_present"].(bool)
		reset := parseSchedulingResetAt(updates[prefix+"reset_at"])
		seconds := parseExtraInt(updates[prefix+"window_seconds"])
		used, known := resolveAccountExtraNumber(updates, prefix+"used_percent")
		reading := OpenAIQuotaObservation{MemberIdentity: member, Pool: pool, Window: window, Present: present, QueryStarted: *started, QueryEnded: *ended, Plan: strings.TrimSpace(plan), WindowSeconds: seconds, UsedPercent: used}
		if reset != nil {
			reading.ResetAt = *reset
		} else {
			reading.ResetAt = *ended
		}
		reading.PeriodStart = reading.ResetAt.Add(-time.Duration(seconds) * time.Second)
		// 单窗口兑换重置不切分另一个窗口的样本。
		resetCount := parseExtraInt(updates["codex_wham_credit_windows_reset"])
		hasFiveHour, _ := updates["codex_wham_5h_window_present"].(bool)
		if pool == "main" && (window == "5h" && resetCount > 0 || window == "7d" && (resetCount > 1 || !hasFiveHour && resetCount == 1)) {
			reading.ResetMarker = redeemed
			if resetTime := parseSchedulingResetAt(redeemed); resetTime != nil && resetTime.After(reading.PeriodStart) && !resetTime.After(*started) {
				reading.PeriodStart = *resetTime
			}
		}
		if window == "7d" {
			reading.ResetMarker += "/" + strings.TrimSpace(optionalExtraString(updates, OpenAIWeeklyPeriodStartKey))
			if periodStart := parseSchedulingResetAt(updates[OpenAIWeeklyPeriodStartKey]); periodStart != nil && periodStart.After(reading.PeriodStart) && !periodStart.After(*started) {
				reading.PeriodStart = *periodStart
			}
		}
		if reading.PeriodStart.After(*started) && reading.PeriodStart.Sub(*started) <= OpenAIQuotaObservationResetJitter {
			reading.PeriodStart = *started
		}
		reading.Verified = known && present && reading.Plan != "" && seconds > 0 && reset != nil && reset.After(*ended) && !reading.PeriodStart.After(*started) && parseExtraInt(updates[prefix+"reported_reset_at"]) > 0 &&
			quotaIdentityConfirmed(quotaMatchObservation(updates["codex_wham_workspace_matched"])) && quotaIdentityConfirmed(quotaMatchObservation(updates["codex_wham_member_matched"]))
		observations = append(observations, reading)
	}
	return observations
}

func optionalExtraString(extra map[string]any, key string) string {
	value, _ := extra[key].(string)
	return value
}
