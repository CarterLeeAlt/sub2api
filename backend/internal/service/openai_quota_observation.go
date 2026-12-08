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
	var observations []OpenAIQuotaObservation
	for _, window := range []string{"5h", "7d"} {
		prefix := "codex_wham_" + window + "_"
		present, _ := updates[prefix+"window_present"].(bool)
		reset := parseSchedulingResetAt(updates[prefix+"reset_at"])
		hasReportedReset := parseExtraInt(updates[prefix+"reported_reset_at"]) > 0
		seconds := parseExtraInt(updates[prefix+"window_seconds"])
		used, known := resolveAccountExtraNumber(updates, prefix+"used_percent")
		reading := OpenAIQuotaObservation{MemberIdentity: member, Pool: pool, Window: window, Present: present, QueryStarted: *started, QueryEnded: *ended, Plan: strings.TrimSpace(plan), WindowSeconds: seconds, UsedPercent: used}
		if reset != nil {
			reading.ResetAt = *reset
		} else {
			reading.ResetAt = *ended
		}
		reading.PeriodStart = reading.ResetAt.Add(-time.Duration(seconds) * time.Second)
		periodCrossedQueryStart := false
		// 先确定窗口自身边界（含同窗换档前移起点），再叠加已确认的兑换时刻与换绑时刻下界，
		// 防止同窗对齐把下界拉回到已确认的重置或换绑时刻之前。
		var periodStartKey, periodEndKey, periodIDKey string
		switch window {
		case "7d":
			periodStartKey, periodEndKey, periodIDKey = OpenAIWeeklyPeriodStartKey, OpenAIWeeklyPeriodEndKey, OpenAIWeeklyPeriodIDKey
		case "5h":
			periodStartKey, periodEndKey, periodIDKey = OpenAIFiveHourPeriodStartKey, OpenAIFiveHourPeriodEndKey, OpenAIFiveHourPeriodIDKey
		}
		if periodStartKey != "" {
			if savedStartStr := strings.TrimSpace(optionalExtraString(updates, periodStartKey)); savedStartStr != "" {
				if periodStart := parseSchedulingResetAt(savedStartStr); periodStart != nil {
					savedEnd := parseSchedulingResetAt(updates[periodEndKey])
					sameWindowByEnd := savedEnd != nil && absDuration(savedEnd.Sub(reading.ResetAt)) <= OpenAIQuotaObservationResetJitter
					if present && known && seconds > 0 && hasReportedReset && reset != nil && reset.After(*ended) &&
						savedEnd != nil && !sameWindowByEnd && savedEnd.After(*ended) && !periodStart.After(*started) &&
						!IsOpenAIQuotaObservationIdleSliding(reading) {
						// 未确认的排期不改变累计边界，原始读数只用于保留观测证据。
						rawReset := reading.ResetAt
						reading.ObservedResetAt = &rawReset
						reading.ScheduleDrift = true
						reading.ResetAt = *savedEnd
						reading.PeriodStart = *periodStart
					} else if periodStart.After(reading.PeriodStart) || sameWindowByEnd {
						if !periodStart.After(*started) {
							reading.PeriodStart = *periodStart
						} else if periodStart.After(reading.PeriodStart) || !IsOpenAIQuotaObservationIdleSliding(reading) {
							// 活跃窗新周期边界落在本次查询起止之间：绝不回退到上一周期起点累计旧成本，
							// 并禁止此跨界过渡样本作为已验证估算基线（空闲滑动 0% 样本保留既有 5s 起点钳制）。
							reading.PeriodStart = *started
							periodCrossedQueryStart = true
						}
					}
				}
			}
		}
		periodID := strings.TrimSpace(optionalExtraString(updates, periodIDKey))
		if periodID == "" {
			periodID = strings.TrimSpace(optionalExtraString(updates, periodStartKey))
		}
		credit := openAIQuotaObservationCreditMarker(updates, window)
		if periodID != "" || window == "7d" {
			reading.ResetMarker = credit + "/" + periodID
		} else {
			reading.ResetMarker = credit
		}
		if floor := OpenAIQuotaObservationPeriodFloor(updates, window); floor != nil && floor.After(reading.PeriodStart) {
			reading.PeriodStart = *floor
			periodCrossedQueryStart = periodCrossedQueryStart || floor.After(*started)
		}
		if !periodCrossedQueryStart && reading.PeriodStart.After(*started) && reading.PeriodStart.Sub(*started) <= OpenAIQuotaObservationResetJitter {
			reading.PeriodStart = *started
		}
		reading.Verified = !periodCrossedQueryStart && known && present && reading.Plan != "" && seconds > 0 && reset != nil && reset.After(*ended) && !reading.PeriodStart.After(*started) && hasReportedReset &&
			quotaIdentityConfirmed(quotaMatchObservation(updates["codex_wham_workspace_matched"])) && quotaIdentityConfirmed(quotaMatchObservation(updates["codex_wham_member_matched"]))
		observations = append(observations, reading)
	}
	return observations
}

func openAIQuotaObservationCreditMarker(updates map[string]any, window string) string {
	if updates["codex_wham_pool"] == "main" && openAICreditResetAppliesToWindow(updates, window) {
		return strings.TrimSpace(optionalExtraString(updates, "codex_wham_credit_redeemed_at"))
	}
	return ""
}

// OpenAIQuotaObservationPeriodFloor is the earliest cutoff allowed by the confirmed identity and redemption.
func OpenAIQuotaObservationPeriodFloor(updates map[string]any, window string) *time.Time {
	bound := parseSchedulingResetAt(updates[OpenAIIdentityBoundAtKey])
	redeemed := parseSchedulingResetAt(openAIQuotaObservationCreditMarker(updates, window))
	if redeemed != nil && (bound == nil || redeemed.After(*bound)) {
		return redeemed
	}
	return bound
}

// IsOpenAIQuotaObservationIdleSliding reports whether an observation represents
// an unactivated 0% window whose reset_at slides forward with wall-clock time.
func IsOpenAIQuotaObservationIdleSliding(obs OpenAIQuotaObservation) bool {
	if !obs.Present || obs.UsedPercent != 0 || obs.WindowSeconds <= 0 || obs.QueryEnded.IsZero() || obs.ResetAt.IsZero() {
		return false
	}
	slack := time.Duration(OpenAIIdleWindowSlackSeconds) * time.Second
	fullWindow := time.Duration(obs.WindowSeconds) * time.Second
	remaining := obs.ResetAt.Sub(obs.QueryEnded)
	return remaining >= fullWindow-slack && remaining <= fullWindow+slack
}

func optionalExtraString(extra map[string]any, key string) string {
	value, _ := extra[key].(string)
	return value
}
