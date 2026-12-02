package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWeeklyQuotaResetEvidence(t *testing.T) {
	base := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	report := func(at, end time.Time, used float64, has5h bool, plan string) map[string]any {
		weekly := &OpenAIRateLimitWindow{UsedPercent: used, LimitWindowSeconds: int64(week.Seconds()), ResetAt: end.Unix(), ResetAfterSeconds: int64(end.Sub(at).Seconds()) - 2}
		limits := &OpenAIRateLimit{PrimaryWindow: weekly}
		if has5h {
			limits.SecondaryWindow = weekly
			limits.PrimaryWindow = &OpenAIRateLimitWindow{LimitWindowSeconds: 18000, UsedPercent: 100, ResetAfterSeconds: 12}
		}
		matched := true
		return buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{RateLimit: limits, PlanType: plan, weeklyIdentity: "same-member",
			workspaceMatched: &matched, memberMatched: &matched}, at, false)
	}
	old := report(base.Add(time.Hour), base.Add(week), 70, true, "team")
	e := ApplyOpenAIWeeklyReset(nil, old)
	require.Equal(t, "first_observation", e.Reason)
	require.NotEmpty(t, old[OpenAIWeeklyPeriodIDKey])
	require.NotEmpty(t, old[OpenAIFiveHourPeriodIDKey])
	require.True(t, base.Equal(e.Start), "use upstream absolute timestamp, not time of HTTP response plus countdown")
	for _, tc := range []struct {
		name, plan, reason, source string
		has5h                      bool
		used                       float64
		end, start                 time.Time
	}{
		{"normal request", "team", "reading_changed", "existing_boundary", true, 71, base.Add(week), base},
		{"same standard tier under another label", "business", "reading_changed", "existing_boundary", true, 71, base.Add(week), base},
		{"single absent short window", "team", "reading_changed", "existing_boundary", false, 71, base.Add(week), base},
		{"unrecognized plan label", "future_business_plan", "reading_changed", "existing_boundary", false, 71, base.Add(week), base},
		{"upgrade between polls after heavy use", "self_serve_business_prolite", "seat_tier_changed", "upstream_weekly_schedule", false, 95, base.Add(week + 90*time.Minute), base.Add(90 * time.Minute)},
		{"weekly usage drop", "team", "reading_changed", "existing_boundary", true, 1, base.Add(week), base},
		{"recognized seat with unchanged end", "self_serve_business_prolite", "seat_tier_changed", "first_confirmed_tier_observation", false, 72, base.Add(week), base.Add(2 * time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := base.Add(2 * time.Hour)
			updates := report(now, tc.end, tc.used, tc.has5h, tc.plan)
			event := ApplyOpenAIWeeklyReset(old, updates)
			require.NotNil(t, event)
			require.Equal(t, tc.reason, event.Reason)
			require.Equal(t, tc.source, event.Source)
			require.Equal(t, 70., event.Previous.UsedPercent)
			require.Equal(t, tc.used, event.Current.UsedPercent)
			if tc.reason == "seat_tier_changed" {
				require.NotEqual(t, old[OpenAIWeeklyPeriodIDKey], updates[OpenAIWeeklyPeriodIDKey])
				require.Equal(t, tc.reason, updates[OpenAIWeeklyPeriodReasonKey])
			} else {
				require.Equal(t, old[OpenAIWeeklyPeriodIDKey], updates[OpenAIWeeklyPeriodIDKey])
			}
			require.True(t, tc.start.Equal(codexWeeklyStatsStart(updates, &UsageProgress{ResetsAt: &tc.end}, now)))
			unchanged := report(now.Add(time.Minute), tc.end, tc.used, tc.has5h, tc.plan)
			require.Nil(t, ApplyOpenAIWeeklyReset(updates, unchanged))
			require.Equal(t, updates[OpenAIWeeklyPeriodStartKey], unchanged[OpenAIWeeklyPeriodStartKey])
		})
	}
	rolled := report(base.Add(week+3*time.Hour), base.Add(2*week), 16, true, "team")
	redeemedAt := base.Add(90 * time.Minute)
	provisional := report(base.Add(2*time.Hour), base.Add(week), 95, false, "self_serve_business_prolite")
	require.Equal(t, "first_confirmed_tier_observation", ApplyOpenAIWeeklyReset(old, provisional).Source)
	next := report(base.Add(3*time.Hour), redeemedAt.Add(week), 95, false, "self_serve_business_prolite")
	confirmed := ApplyOpenAIWeeklyReset(provisional, next)
	require.Equal(t, "reset_time_confirmed", confirmed.Reason)
	require.Equal(t, provisional[OpenAIWeeklyPeriodIDKey], next[OpenAIWeeklyPeriodIDKey])
	require.Equal(t, "upstream_weekly_schedule", confirmed.Source)
	require.True(t, redeemedAt.Equal(confirmed.Start))

	for _, windows := range []int{1, 2} {
		updates := report(base.Add(2*time.Hour), base.Add(week), 95, true, "team")
		updates["codex_wham_credit_redeemed_at"] = redeemedAt.Format(time.RFC3339)
		updates["codex_wham_credit_windows_reset"] = windows
		event := ApplyOpenAIWeeklyReset(old, updates)
		if windows == 2 {
			require.Equal(t, "credit_redeemed_at", event.Source)
			require.True(t, event.Start.Equal(redeemedAt))
			require.NotEqual(t, old[OpenAIWeeklyPeriodIDKey], updates[OpenAIWeeklyPeriodIDKey])
			require.NotEqual(t, old[OpenAIFiveHourPeriodIDKey], updates[OpenAIFiveHourPeriodIDKey])
		} else {
			require.True(t, event.Start.Equal(base), "5h-only redemption must retain the weekly boundary")
			require.Equal(t, old[OpenAIWeeklyPeriodIDKey], updates[OpenAIWeeklyPeriodIDKey])
		}
	}
	require.Equal(t, "window_rollover", ApplyOpenAIWeeklyReset(old, rolled).Reason)
	require.NotEqual(t, old[OpenAIWeeklyPeriodIDKey], rolled[OpenAIWeeklyPeriodIDKey])
	require.Equal(t, base.Add(week).Format(time.RFC3339), rolled[OpenAIWeeklyPeriodStartKey])
	absent := buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{}, base.Add(3*time.Hour), false)
	require.Equal(t, "weekly_window_absent", ApplyOpenAIWeeklyReset(old, absent).Reason)
	restored := report(base.Add(4*time.Hour), base.Add(week), 2, true, "team")
	require.Equal(t, "reading_changed", ApplyOpenAIWeeklyReset(absent, restored).Reason)
	require.Equal(t, base.Format(time.RFC3339), restored[OpenAIWeeklyPeriodStartKey])
	// 未过重置时刻沿用已记录的周起点；已过重置时刻时切到重置点，不再倒捞上一周期日志。
	require.True(t, base.Equal(codexWeeklyStatsStart(old, &UsageProgress{ResetsAt: &e.Current.ResetAt}, base.Add(week-time.Minute))))
	require.True(t, e.Current.ResetAt.Equal(codexWeeklyStatsStart(old, &UsageProgress{ResetsAt: &e.Current.ResetAt}, base.Add(week+time.Minute))))

	weeklyOnly := report(base.Add(time.Hour), base.Add(week), 30, false, "prolite")
	ApplyOpenAIWeeklyReset(nil, weeklyOnly)
	upgraded := report(base.Add(2*time.Hour), base.Add(week), 60, false, "pro")
	require.Equal(t, "seat_tier_changed", ApplyOpenAIWeeklyReset(weeklyOnly, upgraded).Reason)
	weeklyReset := report(base.Add(2*time.Hour), base.Add(week), 60, false, "prolite")
	weeklyReset["codex_wham_credit_redeemed_at"] = redeemedAt.Format(time.RFC3339)
	weeklyReset["codex_wham_credit_windows_reset"] = 1
	require.Equal(t, "credit_redeemed_at", ApplyOpenAIWeeklyReset(weeklyOnly, weeklyReset).Source)

	// 仅在排期变化但用量未下降时走两轮确认（防单次上游抖动）。
	ambiguousSchedule := report(base.Add(2*time.Hour), redeemedAt.Add(week), 40, false, "prolite")
	require.Equal(t, "existing_boundary", ApplyOpenAIWeeklyReset(weeklyOnly, ambiguousSchedule).Source)
	repeated := report(base.Add(3*time.Hour), redeemedAt.Add(week), 60, false, "prolite")
	require.Equal(t, "new_weekly_schedule_confirmed", ApplyOpenAIWeeklyReset(ambiguousSchedule, repeated).Reason)
	require.Equal(t, redeemedAt.Format(time.RFC3339), repeated[OpenAIWeeklyPeriodStartKey])

	// 排期落入观测间隙且用量同步下降（提前重置）应首轮立即确认，不再卡在 PendingSchedule。
	earlyResetSchedule := report(base.Add(2*time.Hour), redeemedAt.Add(week), 0, false, "prolite")
	earlyEvent := ApplyOpenAIWeeklyReset(weeklyOnly, earlyResetSchedule)
	require.NotNil(t, earlyEvent)
	require.Equal(t, "usage_reset_observed", earlyEvent.Reason)
	require.Equal(t, "upstream_weekly_schedule", earlyEvent.Source)
	require.Equal(t, redeemedAt.Format(time.RFC3339), earlyResetSchedule[OpenAIWeeklyPeriodStartKey])
}

func TestWeeklyQuotaEvidenceRecordsIdentityWithoutInferringMissingIDs(t *testing.T) {
	observed := time.Date(2026, 11, 28, 1, 28, 3, 0, time.UTC)
	end := observed.Add(3 * 24 * time.Hour)
	usage := &OpenAIQuotaUsage{PlanType: "team", RateLimit: &OpenAIRateLimit{PrimaryWindow: &OpenAIRateLimitWindow{LimitWindowSeconds: 604800, ResetAt: end.Unix(), UsedPercent: 4}}}
	usage.workspaceMatched = quotaIdentityMatches("workspace", "workspace")
	usage.memberMatched = quotaIdentityMatches("member-21", "")
	previous := buildCodexWhamWindowExtraUpdates(usage, observed, false)
	first := ApplyOpenAIWeeklyReset(nil, previous)
	require.True(t, *first.Current.WorkspaceMatched)
	require.Nil(t, first.Current.MemberMatched)
	usage.memberMatched = quotaIdentityMatches("member-21", "member-50")
	next := buildCodexWhamWindowExtraUpdates(usage, observed.Add(time.Minute), false)
	change := ApplyOpenAIWeeklyReset(previous, next)
	require.NotNil(t, change)
	require.False(t, *change.Current.MemberMatched)
	require.Equal(t, "weekly_identity_mismatched", change.Reason)
	require.Equal(t, previous[OpenAIWeeklyPeriodStartKey], next[OpenAIWeeklyPeriodStartKey])
}

func TestWeeklyQuotaSeatTierChangeUsesNewFiveHourStartInGap(t *testing.T) {
	base := time.Date(2026, 12, 1, 3, 13, 59, 0, time.UTC)
	fiveHourStart := base.Add(43 * time.Second) // 03:14:42
	observedAt := base.Add(61 * time.Second)    // 03:15:00
	weekEnd := time.Date(2026, 12, 1, 15, 46, 39, 0, time.UTC)
	matched := true

	prolite := buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{
		PlanType: "self_serve_business_prolite",
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow: &OpenAIRateLimitWindow{UsedPercent: 16, LimitWindowSeconds: 604800, ResetAt: base.Add(7 * 24 * time.Hour).Unix()},
		},
		weeklyIdentity: "member-21", workspaceMatched: &matched, memberMatched: &matched,
	}, base, false)
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, prolite))

	team := buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{
		PlanType: "team",
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 13, LimitWindowSeconds: 18000, ResetAt: fiveHourStart.Add(5 * time.Hour).Unix()},
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 51, LimitWindowSeconds: 604800, ResetAt: weekEnd.Unix()},
		},
		weeklyIdentity: "member-21", workspaceMatched: &matched, memberMatched: &matched,
	}, observedAt, false)
	event := ApplyOpenAIWeeklyReset(prolite, team)
	require.NotNil(t, event)
	require.Equal(t, "seat_tier_changed", event.Reason)
	require.Equal(t, "first_confirmed_tier_observation", event.Source)
	require.True(t, fiveHourStart.Equal(event.Start), "新出现的 5h 窗口起点落在观测间隙内，应作为 7d 切换边界")

	// 当新 7d 排期起点（03:14:50）也落在观测间隙内但晚于新 5h 起点（03:14:42）时，取更早的 5h 起点避免丢掉前 8 秒消耗。
	newWeekStart := fiveHourStart.Add(8 * time.Second)
	teamNewSched := buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{
		PlanType: "team",
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 13, LimitWindowSeconds: 18000, ResetAt: fiveHourStart.Add(5 * time.Hour).Unix()},
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 51, LimitWindowSeconds: 604800, ResetAt: newWeekStart.Add(7 * 24 * time.Hour).Unix()},
		},
		weeklyIdentity: "member-21", workspaceMatched: &matched, memberMatched: &matched,
	}, observedAt, false)
	event2 := ApplyOpenAIWeeklyReset(prolite, teamNewSched)
	require.NotNil(t, event2)
	require.Equal(t, "seat_tier_changed", event2.Reason)
	require.Equal(t, "upstream_weekly_schedule", event2.Source)
	require.True(t, fiveHourStart.Equal(event2.Start), "新 5h 起点早于新 7d 排期起点时应取更早时刻")
}

func TestWeeklyQuotaIdleSlidingResetSelfHealAndActivation(t *testing.T) {
	base := time.Date(2026, 11, 28, 4, 50, 7, 0, time.UTC)
	week := 7 * 24 * time.Hour
	matched := true
	makeSnap := func(at, end time.Time, used7d, used5h float64, resetAfter7d int64) map[string]any {
		return buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{
			PlanType: "team",
			RateLimit: &OpenAIRateLimit{
				PrimaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        used5h,
					LimitWindowSeconds: 18000,
					ResetAt:            at.Add(5 * time.Hour).Unix(),
					ResetAfterSeconds:  18000,
				},
				SecondaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        used7d,
					LimitWindowSeconds: int64(week.Seconds()),
					ResetAt:            end.Unix(),
					ResetAfterSeconds:  resetAfter7d,
				},
			},
			weeklyIdentity:   "member-52",
			workspaceMatched: &matched,
			memberMatched:    &matched,
		}, at, false)
	}

	// 复现线上账号 52：原周期 11-28 -> 12-05，已用 31%。
	old := makeSnap(base.Add(3*24*time.Hour), base.Add(week), 31, 0, int64((4 * 24 * time.Hour).Seconds()))
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, old))
	require.Equal(t, base.Format(time.RFC3339), old[OpenAIWeeklyPeriodStartKey])

	// 12-02 04:28:49 官方提前重置，WHAM 返回 used=0, reset_after_seconds=604800（空闲滑窗）。
	tReset := time.Date(2026, 12, 2, 4, 28, 49, 0, time.UTC)
	idle1 := makeSnap(tReset, tReset.Add(week), 0, 0, int64(week.Seconds()))
	ev1 := ApplyOpenAIWeeklyReset(old, idle1)
	require.NotNil(t, ev1)
	require.Equal(t, "idle_window_reset", ev1.Reason)
	require.Equal(t, tReset.Format(time.RFC3339), idle1[OpenAIWeeklyPeriodStartKey])

	// 后续空闲轮询：静默前移 period_start，不再制造 reading_changed 审计噪音。
	tIdle2 := tReset.Add(10 * time.Minute)
	idle2 := makeSnap(tIdle2, tIdle2.Add(week), 0, 0, int64(week.Seconds()))
	require.Nil(t, ApplyOpenAIWeeklyReset(idle1, idle2))
	require.Equal(t, tIdle2.Format(time.RFC3339), idle2[OpenAIWeeklyPeriodStartKey])

	// 流量恢复于 tIdle2 + 4m，锁定新排期（不再满窗滑窗）：首轮即确认 window_activated。
	tActivate := tIdle2.Add(4 * time.Minute)
	tPollActive := tActivate.Add(6 * time.Minute)
	active := makeSnap(tPollActive, tActivate.Add(week), 0, 2, int64(week.Seconds())-360)
	evAct := ApplyOpenAIWeeklyReset(idle2, active)
	require.NotNil(t, evAct)
	require.Equal(t, "window_activated", evAct.Reason)
	require.Equal(t, tActivate.Format(time.RFC3339), active[OpenAIWeeklyPeriodStartKey])

	// 复现修复前已卡死的线上行：saved 停在 11-28，previous 已是 12-02 08:51 的空闲滑窗。
	stuck := makeSnap(time.Date(2026, 12, 2, 8, 51, 0, 0, time.UTC), time.Date(2026, 12, 9, 8, 51, 0, 0, time.UTC), 0, 0, int64(week.Seconds()))
	stuck[OpenAIWeeklyPeriodStartKey] = base.Format(time.RFC3339Nano)
	stuck[OpenAIWeeklyPeriodEndKey] = base.Add(week).Format(time.RFC3339Nano)
	// 读取层无需等下次轮询就能立刻纠偏，不再倒捞 11-28 旧请求。
	stuckEnd := time.Date(2026, 12, 9, 8, 51, 0, 0, time.UTC)
	require.Equal(t, time.Date(2026, 12, 2, 8, 51, 0, 0, time.UTC),
		codexWeeklyStatsStart(stuck, &UsageProgress{Utilization: 0, ResetsAt: &stuckEnd}, time.Date(2026, 12, 2, 8, 52, 0, 0, time.UTC)))
	// 下次轮询时持久化边界也一次自愈，且再往后静默滑窗。
	tHeal := time.Date(2026, 12, 2, 9, 1, 0, 0, time.UTC)
	healed := makeSnap(tHeal, tHeal.Add(week), 0, 0, int64(week.Seconds()))
	healEvent := ApplyOpenAIWeeklyReset(stuck, healed)
	require.NotNil(t, healEvent)
	require.Equal(t, "idle_window_reset", healEvent.Reason)
	require.Equal(t, tHeal.Format(time.RFC3339), healed[OpenAIWeeklyPeriodStartKey])
}

func TestWeeklyAndFiveHourSameResetAtZeroingAndIdentityChange(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	matched := true
	build := func(at time.Time, used5h, used7d float64, identity, plan string) map[string]any {
		return buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{
			PlanType: plan,
			RateLimit: &OpenAIRateLimit{
				PrimaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        used5h,
					LimitWindowSeconds: 18000,
					ResetAt:            base.Add(5 * time.Hour).Unix(),
					ResetAfterSeconds:  int64(base.Add(5 * time.Hour).Sub(at).Seconds()),
				},
				SecondaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        used7d,
					LimitWindowSeconds: int64(week.Seconds()),
					ResetAt:            base.Add(week).Unix(),
					ResetAfterSeconds:  int64(base.Add(week).Sub(at).Seconds()),
				},
			},
			weeklyIdentity:   identity,
			workspaceMatched: &matched,
			memberMatched:    &matched,
		}, at, false)
	}

	old := build(base.Add(time.Hour), 45, 60, "member-A", "team")
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, old))

	// 同 reset_at 下官方/官网外部重置归零：7d 与 5h 均切至当次观测时刻。
	tZero := base.Add(2 * time.Hour)
	zeroed := build(tZero, 0, 0, "member-A", "team")
	ev := ApplyOpenAIWeeklyReset(old, zeroed)
	require.NotNil(t, ev)
	require.Equal(t, "usage_reset_observed", ev.Reason)
	require.NotEqual(t, old[OpenAIWeeklyPeriodIDKey], zeroed[OpenAIWeeklyPeriodIDKey])
	require.NotEqual(t, old[OpenAIFiveHourPeriodIDKey], zeroed[OpenAIFiveHourPeriodIDKey])
	require.Equal(t, "first_observation_after_reset", ev.Source)
	require.Equal(t, tZero.Format(time.RFC3339), zeroed[OpenAIWeeklyPeriodStartKey])
	require.Equal(t, tZero.Format(time.RFC3339), zeroed[OpenAIFiveHourPeriodStartKey])

	// 换绑/身份变化：不得残留旧账号的 period_start，且记录身份绑定下界阻止倒捞换绑前日志。
	tRebind := base.Add(3 * time.Hour)
	rebound := build(tRebind, 10, 15, "member-B", "team")
	evRebind := ApplyOpenAIWeeklyReset(zeroed, rebound)
	require.NotNil(t, evRebind)
	require.Equal(t, "weekly_identity_changed", evRebind.Reason)
	require.NotEqual(t, zeroed[OpenAIWeeklyPeriodIDKey], rebound[OpenAIWeeklyPeriodIDKey])
	require.NotEqual(t, zeroed[OpenAIFiveHourPeriodIDKey], rebound[OpenAIFiveHourPeriodIDKey])
	require.True(t, isOpenAIQuotaSnapshotExtraKey(OpenAIWeeklyPeriodIDKey))
	require.True(t, isOpenAIQuotaSnapshotExtraKey(OpenAIFiveHourPeriodIDKey))
	require.Equal(t, tRebind.Format(time.RFC3339), rebound[OpenAIWeeklyPeriodStartKey])
	require.Equal(t, tRebind.Format(time.RFC3339), rebound[OpenAIFiveHourPeriodStartKey])
	require.Equal(t, tRebind.Format(time.RFC3339), rebound[OpenAIIdentityBoundAtKey])
	weekEnd := base.Add(week)
	require.Equal(t, tRebind, codexWeeklyStatsStart(rebound, &UsageProgress{Utilization: 15, ResetsAt: &weekEnd}, tRebind.Add(time.Minute)))

	// 扩展套餐支持：team -> enterprise 应识别为 seat_tier_changed。
	tUpgrade := base.Add(4 * time.Hour)
	upgraded := build(tUpgrade, 10, 15, "member-B", "enterprise")
	evUpgrade := ApplyOpenAIWeeklyReset(rebound, upgraded)
	require.NotNil(t, evUpgrade)
	require.Equal(t, "seat_tier_changed", evUpgrade.Reason)
	require.NotEqual(t, rebound[OpenAIWeeklyPeriodIDKey], upgraded[OpenAIWeeklyPeriodIDKey])
	require.NotEqual(t, rebound[OpenAIFiveHourPeriodIDKey], upgraded[OpenAIFiveHourPeriodIDKey])
	require.Equal(t, tUpgrade.Format(time.RFC3339), upgraded[OpenAIWeeklyPeriodStartKey])
}

func TestWeeklyQuotaSeatTierChangeEightSecondGapPreservedByReaderAndObservationZeroing(t *testing.T) {
	base := time.Date(2026, 12, 1, 3, 13, 59, 0, time.UTC)
	fiveHourStart := base.Add(43 * time.Second)
	newWeekStart := fiveHourStart.Add(8 * time.Second)
	newWeekEnd := newWeekStart.Add(7 * 24 * time.Hour)
	observedAt := base.Add(61 * time.Second)
	matched := true

	prolite := buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{
		PlanType: "self_serve_business_prolite",
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow: &OpenAIRateLimitWindow{UsedPercent: 16, LimitWindowSeconds: 604800, ResetAt: base.Add(7 * 24 * time.Hour).Unix()},
		},
		weeklyIdentity: "member-21", workspaceMatched: &matched, memberMatched: &matched,
	}, base, false)
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, prolite))

	teamNewSched := buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{
		PlanType: "team",
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 13, LimitWindowSeconds: 18000, ResetAt: fiveHourStart.Add(5 * time.Hour).Unix()},
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 51, LimitWindowSeconds: 604800, ResetAt: newWeekEnd.Unix()},
		},
		weeklyIdentity: "member-21", workspaceMatched: &matched, memberMatched: &matched,
	}, observedAt, false)
	ev := ApplyOpenAIWeeklyReset(prolite, teamNewSched)
	require.NotNil(t, ev)
	require.Equal(t, "seat_tier_changed", ev.Reason)
	// 读取端凭 period_end 对齐保留比 7d 名义起点早 8s 的换档起点，不得丢弃。
	gotStart := codexWeeklyStatsStart(teamNewSched, &UsageProgress{Utilization: 51, ResetsAt: &newWeekEnd}, observedAt.Add(time.Minute))
	require.True(t, fiveHourStart.Equal(gotStart))

	// 同 reset_at 归零时使用 query_started 作为新起点，保证账本样本不把旧周期成本计入新段。
	qStart := observedAt.Add(10 * time.Minute)
	qEnd := qStart.Add(2 * time.Second)
	zeroed := buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{
		PlanType: "team",
		RateLimit: &OpenAIRateLimit{
			PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 0, LimitWindowSeconds: 18000, ResetAt: fiveHourStart.Add(5 * time.Hour).Unix()},
			SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 0, LimitWindowSeconds: 604800, ResetAt: newWeekEnd.Unix()},
		},
		weeklyIdentity: "member-21", workspaceMatched: &matched, memberMatched: &matched,
		windowsQueryStartedAt: qStart,
	}, qEnd, false)
	evZero := ApplyOpenAIWeeklyReset(teamNewSched, zeroed)
	require.NotNil(t, evZero)
	require.Equal(t, "usage_reset_observed", evZero.Reason)
	require.True(t, qStart.Equal(evZero.Start))
	acc := &Account{ID: 21, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "ws-21", "chatgpt_user_id": "user-21",
	}}
	obs := BuildOpenAIQuotaObservations(acc, zeroed)
	require.Len(t, obs, 2)
	for _, o := range obs {
		require.True(t, o.PeriodStart.Equal(qStart), "同排期归零样本起点应对齐 query_started，防止旧周期费用串入新段")
	}
}

func TestCreditResetSingleWindowAttributionAndObservationConsistency(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	matched := true
	build := func(at time.Time, used5h, used7d float64, redeemed string, windowsReset int) map[string]any {
		u := &OpenAIQuotaUsage{
			PlanType: "team",
			RateLimit: &OpenAIRateLimit{
				PrimaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        used5h,
					LimitWindowSeconds: 18000,
					ResetAt:            base.Add(5 * time.Hour).Unix(),
					ResetAfterSeconds:  int64(base.Add(5 * time.Hour).Sub(at).Seconds()),
				},
				SecondaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        used7d,
					LimitWindowSeconds: int64(week.Seconds()),
					ResetAt:            base.Add(week).Unix(),
					ResetAfterSeconds:  int64(base.Add(week).Sub(at).Seconds()),
				},
			},
			weeklyIdentity:        "member-7d-only",
			workspaceMatched:      &matched,
			memberMatched:         &matched,
			creditRedeemedAt:      redeemed,
			creditWindowsReset:    windowsReset,
			windowsQueryStartedAt: at.Add(-time.Second),
		}
		return buildCodexWhamWindowExtraUpdates(u, at, false)
	}

	// 双窗账号：5h=0%, 7d=95%，手动重置卡返回 windows_reset=1，仅 7d 被清空。
	old := build(base.Add(time.Hour), 0, 95, "", 0)
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, old))

	redeemedAt := base.Add(90 * time.Minute)
	after := build(base.Add(2*time.Hour), 0, 0, redeemedAt.Format(time.RFC3339), 1)
	ev := ApplyOpenAIWeeklyReset(old, after)
	require.NotNil(t, ev)
	require.Equal(t, "weekly_credit_redeemed", ev.Reason)
	require.Equal(t, "7d", after[OpenAICreditResetWindowsKey])
	require.Equal(t, redeemedAt.Format(time.RFC3339), after[OpenAIWeeklyPeriodStartKey])
	require.Equal(t, base.Format(time.RFC3339), after[OpenAIFiveHourPeriodStartKey])

	// 验证观测账本归属：7d 拿到重置标记，5h 不被误标。
	acc := &Account{ID: 52, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "ws-1", "chatgpt_user_id": "user-1",
	}}
	obs := BuildOpenAIQuotaObservations(acc, after)
	require.Len(t, obs, 2)
	for _, o := range obs {
		switch o.Window {
		case "5h":
			require.NotContains(t, o.ResetMarker, redeemedAt.Format(time.RFC3339), "仅清 7d 时不得把重置标记错挂到 5h")
		case "7d":
			require.Contains(t, o.ResetMarker, redeemedAt.Format(time.RFC3339))
			require.True(t, o.PeriodStart.Equal(redeemedAt))
		}
	}

	// 下一轮轮询仍携带同一 redeemedAt 时必须保持 "7d" 归属不漂回 "5h"。
	after2 := build(base.Add(2*time.Hour+10*time.Minute), 5, 2, redeemedAt.Format(time.RFC3339), 1)
	_ = ApplyOpenAIWeeklyReset(after, after2)
	require.Equal(t, "7d", after2[OpenAICreditResetWindowsKey])
	require.Equal(t, redeemedAt.Format(time.RFC3339), after2[OpenAIWeeklyPeriodStartKey])
}

func TestApplyOpenAIWeeklyReset_ActiveLegacyStalePeriodEndSelfHeals(t *testing.T) {
	staleStart := time.Date(2026, 12, 1, 8, 29, 10, 0, time.UTC)
	staleEnd := staleStart.Add(7 * 24 * time.Hour)
	stale5hStart := time.Date(2026, 12, 2, 3, 29, 10, 0, time.UTC)
	stale5hEnd := stale5hStart.Add(5 * time.Hour)

	activeStart := time.Date(2026, 12, 2, 8, 58, 24, 0, time.UTC)
	activeEnd := activeStart.Add(7 * 24 * time.Hour)
	active5hEnd := activeStart.Add(5 * time.Hour)

	build := func(at time.Time, end5h, end7d time.Time, u5h, u7d float64) map[string]any {
		matched := true
		u := &OpenAIQuotaUsage{
			PlanType: "team",
			RateLimit: &OpenAIRateLimit{
				PrimaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        u5h,
					LimitWindowSeconds: 18000,
					ResetAt:            end5h.Unix(),
					ResetAfterSeconds:  int64(end5h.Sub(at).Seconds()),
				},
				SecondaryWindow: &OpenAIRateLimitWindow{
					UsedPercent:        u7d,
					LimitWindowSeconds: 604800,
					ResetAt:            end7d.Unix(),
					ResetAfterSeconds:  int64(end7d.Sub(at).Seconds()),
				},
			},
			weeklyIdentity:        "acct-21",
			workspaceMatched:      &matched,
			memberMatched:         &matched,
			windowsQueryStartedAt: at.Add(-time.Second),
		}
		return buildCodexWhamWindowExtraUpdates(u, at, false)
	}

	// 模拟升级前遗留状态：tracking.LastValid 已落在新周期，但库内 period_start/period_end 仍卡在旧周期。
	prev := build(time.Date(2026, 12, 2, 12, 26, 56, 0, time.UTC), active5hEnd, activeEnd, 63, 10)
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, prev))
	prev[OpenAIWeeklyPeriodStartKey] = staleStart.Format(time.RFC3339)
	prev[OpenAIWeeklyPeriodEndKey] = staleEnd.Format(time.RFC3339)
	prev[OpenAIFiveHourPeriodStartKey] = stale5hStart.Format(time.RFC3339)
	prev[OpenAIFiveHourPeriodEndKey] = stale5hEnd.Format(time.RFC3339)

	// 下一轮采样存在上游 1 秒抖动，仍属同一稳定周期，应一次性将 7d 与 5h 库内边界写侧自愈对齐。
	nextEnd5h := active5hEnd.Add(-time.Second)
	nextEnd7d := activeEnd.Add(-time.Second)
	curr := build(time.Date(2026, 12, 2, 12, 37, 5, 0, time.UTC), nextEnd5h, nextEnd7d, 63, 10)
	ev := ApplyOpenAIWeeklyReset(prev, curr)
	require.NotNil(t, ev)
	require.Equal(t, "new_weekly_schedule_confirmed", ev.Reason)
	require.Equal(t, prev[OpenAIWeeklyPeriodIDKey], curr[OpenAIWeeklyPeriodIDKey])
	require.Equal(t, prev[OpenAIFiveHourPeriodIDKey], curr[OpenAIFiveHourPeriodIDKey])
	require.Equal(t, nextEnd7d.Add(-7*24*time.Hour).Format(time.RFC3339Nano), curr[OpenAIWeeklyPeriodStartKey])
	require.Equal(t, nextEnd7d.Format(time.RFC3339Nano), curr[OpenAIWeeklyPeriodEndKey])
	require.Equal(t, nextEnd5h.Add(-5*time.Hour).Format(time.RFC3339Nano), curr[OpenAIFiveHourPeriodStartKey])
	require.Equal(t, nextEnd5h.Format(time.RFC3339Nano), curr[OpenAIFiveHourPeriodEndKey])

	// 自愈后的下一次采样若上游 reset_at 回抖 +1s，写侧、统计读侧与 5h/7d 观测账本起点均保持对齐。
	jitterEnd5h := nextEnd5h.Add(time.Second)
	jitterEnd7d := nextEnd7d.Add(time.Second)
	curr2 := build(time.Date(2026, 12, 2, 12, 42, 5, 0, time.UTC), jitterEnd5h, jitterEnd7d, 63, 10)
	ev2 := ApplyOpenAIWeeklyReset(curr, curr2)
	require.NotNil(t, ev2)
	require.Equal(t, "reading_changed", ev2.Reason)
	require.Equal(t, curr[OpenAIWeeklyPeriodIDKey], curr2[OpenAIWeeklyPeriodIDKey])
	require.Equal(t, curr[OpenAIFiveHourPeriodIDKey], curr2[OpenAIFiveHourPeriodIDKey])
	require.Equal(t, curr[OpenAIWeeklyPeriodStartKey], curr2[OpenAIWeeklyPeriodStartKey])
	require.Equal(t, curr[OpenAIWeeklyPeriodEndKey], curr2[OpenAIWeeklyPeriodEndKey])
	require.Equal(t, curr[OpenAIFiveHourPeriodStartKey], curr2[OpenAIFiveHourPeriodStartKey])
	require.Equal(t, curr[OpenAIFiveHourPeriodEndKey], curr2[OpenAIFiveHourPeriodEndKey])
	want5hStart := nextEnd5h.Add(-5 * time.Hour)
	want7dStart := nextEnd7d.Add(-7 * 24 * time.Hour)
	// 5h 活跃态（Utilization > 0）读侧有意保留 5s 时钟偏差缓冲；7d 读侧与 5h/7d 账本起点则精确对齐落盘值。
	require.True(t, want5hStart.Add(-OpenAIQuotaObservationResetJitter).Equal(codexFiveHourStatsStart(curr2, &UsageProgress{Utilization: 63, ResetsAt: &jitterEnd5h}, time.Date(2026, 12, 2, 12, 42, 5, 0, time.UTC))))
	require.True(t, want7dStart.Equal(codexWeeklyStatsStart(curr2, &UsageProgress{Utilization: 10, ResetsAt: &jitterEnd7d}, time.Date(2026, 12, 2, 12, 42, 5, 0, time.UTC))))
	acc := &Account{ID: 21, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
		"chatgpt_account_id": "ws-21", "chatgpt_user_id": "user-21",
	}}
	obs := BuildOpenAIQuotaObservations(acc, curr2)
	require.Len(t, obs, 2)
	before := BuildOpenAIQuotaObservations(acc, prev)
	for i := range obs {
		require.Equal(t, before[i].ResetMarker, obs[i].ResetMarker)
	}
	for _, o := range obs {
		switch o.Window {
		case "5h":
			require.True(t, o.PeriodStart.Equal(want5hStart), "5h 账本起点在 +1s 回抖时应保持与落盘/统计起点一致")
		case "7d":
			require.True(t, o.PeriodStart.Equal(want7dStart), "7d 账本起点在 +1s 回抖时应保持与落盘/统计起点一致")
		}
	}

	// 若当前周期内已有手动提前的起点（saved > nominalStart），即使 period_end 异常漂移也不得把起点往回拉。
	manualStart := activeStart.Add(2 * time.Hour)
	curr[OpenAIWeeklyPeriodStartKey] = manualStart.Format(time.RFC3339)
	curr[OpenAIWeeklyPeriodEndKey] = staleEnd.Format(time.RFC3339)
	curr3 := build(time.Date(2026, 12, 2, 12, 47, 5, 0, time.UTC), nextEnd5h, nextEnd7d, 64, 11)
	ev3 := ApplyOpenAIWeeklyReset(curr, curr3)
	require.NotNil(t, ev3)
	require.Equal(t, "reading_changed", ev3.Reason)
	require.Equal(t, manualStart.Format(time.RFC3339), curr3[OpenAIWeeklyPeriodStartKey])

	// 成员身份未核实（memberMatched == nil）或已过期排期（ResetAt <= ObservedAt）均不得触发写侧自愈。
	buildUnverified := func(at, end5h, end7d time.Time) map[string]any {
		matched := true
		u := &OpenAIQuotaUsage{
			PlanType: "team",
			RateLimit: &OpenAIRateLimit{
				PrimaryWindow:   &OpenAIRateLimitWindow{UsedPercent: 63, LimitWindowSeconds: 18000, ResetAt: end5h.Unix()},
				SecondaryWindow: &OpenAIRateLimitWindow{UsedPercent: 10, LimitWindowSeconds: 604800, ResetAt: end7d.Unix()},
			},
			weeklyIdentity:        "acct-21",
			workspaceMatched:      &matched,
			memberMatched:         nil,
			windowsQueryStartedAt: at.Add(-time.Second),
		}
		return buildCodexWhamWindowExtraUpdates(u, at, false)
	}
	unverPrev := buildUnverified(time.Date(2026, 12, 2, 12, 26, 56, 0, time.UTC), active5hEnd, activeEnd)
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, unverPrev))
	unverPrev[OpenAIWeeklyPeriodStartKey] = staleStart.Format(time.RFC3339)
	unverPrev[OpenAIWeeklyPeriodEndKey] = staleEnd.Format(time.RFC3339)
	unverCurr := buildUnverified(time.Date(2026, 12, 2, 12, 37, 5, 0, time.UTC), nextEnd5h, nextEnd7d)
	evUnver := ApplyOpenAIWeeklyReset(unverPrev, unverCurr)
	require.NotNil(t, evUnver)
	require.Equal(t, "reading_changed", evUnver.Reason)
	require.Equal(t, staleStart.Format(time.RFC3339), unverCurr[OpenAIWeeklyPeriodStartKey])

	expiredAt := activeEnd.Add(time.Minute)
	expPrev := build(expiredAt, active5hEnd, activeEnd, 63, 10)
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, expPrev))
	expPrev[OpenAIWeeklyPeriodStartKey] = staleStart.Format(time.RFC3339)
	expPrev[OpenAIWeeklyPeriodEndKey] = staleEnd.Format(time.RFC3339)
	expCurr := build(expiredAt.Add(time.Minute), active5hEnd, activeEnd, 63, 10)
	require.Nil(t, ApplyOpenAIWeeklyReset(expPrev, expCurr))
	require.Equal(t, staleStart.Format(time.RFC3339), expCurr[OpenAIWeeklyPeriodStartKey])

	// PendingSchedule 在第二轮存在 1 秒上游抖动时仍可正常完成二次确认；若第二轮缺少绝对排期则不得确认。
	basePoll := build(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), active5hEnd, activeEnd, 20, 10)
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, basePoll))
	shiftedEnd7d := time.Date(2026, 12, 2, 10, 30, 0, 0, time.UTC).Add(7 * 24 * time.Hour)
	pendingPoll := build(time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC), active5hEnd, shiftedEnd7d, 25, 15)
	evPending := ApplyOpenAIWeeklyReset(basePoll, pendingPoll)
	require.NotNil(t, evPending)
	require.Equal(t, "reading_changed", evPending.Reason)
	relativeOnlyPoll := build(time.Date(2026, 12, 2, 11, 3, 0, 0, time.UTC), active5hEnd, shiftedEnd7d, 26, 15)
	relativeOnlyPoll["codex_wham_7d_reported_reset_at"] = 0
	evRelOnly := ApplyOpenAIWeeklyReset(pendingPoll, relativeOnlyPoll)
	require.NotNil(t, evRelOnly)
	require.Equal(t, "reading_changed", evRelOnly.Reason)
	require.Equal(t, basePoll[OpenAIWeeklyPeriodStartKey], relativeOnlyPoll[OpenAIWeeklyPeriodStartKey])
	confirmPoll := build(time.Date(2026, 12, 2, 11, 5, 0, 0, time.UTC), active5hEnd, shiftedEnd7d.Add(-time.Second), 30, 16)
	evConfirm := ApplyOpenAIWeeklyReset(pendingPoll, confirmPoll)
	require.NotNil(t, evConfirm)
	require.Equal(t, "new_weekly_schedule_confirmed", evConfirm.Reason)
	require.Equal(t, shiftedEnd7d.Add(-time.Second).Add(-7*24*time.Hour).Format(time.RFC3339Nano), confirmPoll[OpenAIWeeklyPeriodStartKey])
	require.NotEqual(t, pendingPoll[OpenAIWeeklyPeriodIDKey], confirmPoll[OpenAIWeeklyPeriodIDKey], "pending schedule confirmation must advance period_id")

	// 同成员两个账号（老账号 window_rollover vs 新账号 first_observation）看到同一新周期时生成相同周期编号。
	rollEnd5h := active5hEnd.Add(5 * time.Hour)
	rollEnd7d := activeEnd.Add(7 * 24 * time.Hour)
	accountARoll := build(activeEnd.Add(10*time.Minute), rollEnd5h, rollEnd7d, 5, 3)
	accountBFirst := build(activeEnd.Add(10*time.Minute), rollEnd5h, rollEnd7d, 5, 3)
	evARoll := ApplyOpenAIWeeklyReset(basePoll, accountARoll)
	evBFirst := ApplyOpenAIWeeklyReset(nil, accountBFirst)
	require.NotNil(t, evARoll)
	require.Equal(t, "window_rollover", evARoll.Reason)
	require.NotNil(t, evBFirst)
	require.Equal(t, "first_observation", evBFirst.Reason)
	require.Equal(t, accountARoll[OpenAIWeeklyPeriodIDKey], accountBFirst[OpenAIWeeklyPeriodIDKey])
	require.Equal(t, accountARoll[OpenAIFiveHourPeriodIDKey], accountBFirst[OpenAIFiveHourPeriodIDKey])

	// 前一次仍在旧 period_end 容差内（+5s）、仅本次跨出容差（+6s）时，不得由单次越界直接自愈。
	borderBase := build(time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), active5hEnd, activeEnd, 20, 10)
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, borderBase))
	borderPrev := build(time.Date(2026, 12, 2, 12, 5, 0, 0, time.UTC), active5hEnd, activeEnd.Add(OpenAIQuotaObservationResetJitter), 21, 10)
	_ = ApplyOpenAIWeeklyReset(borderBase, borderPrev)
	borderCurr := build(time.Date(2026, 12, 2, 12, 10, 0, 0, time.UTC), active5hEnd, activeEnd.Add(OpenAIQuotaObservationResetJitter+time.Second), 22, 10)
	evBorder := ApplyOpenAIWeeklyReset(borderPrev, borderCurr)
	require.NotNil(t, evBorder)
	require.Equal(t, "reading_changed", evBorder.Reason)
	require.Equal(t, borderBase[OpenAIWeeklyPeriodStartKey], borderCurr[OpenAIWeeklyPeriodStartKey])

	// 待确认序列中间插入缺窗（weekly_window_absent）时，恢复首轮不得借缺窗前 LastValid 绕过连续两轮确认。
	absentMid := buildCodexWhamWindowExtraUpdates(&OpenAIQuotaUsage{}, time.Date(2026, 12, 2, 11, 2, 0, 0, time.UTC), false)
	evAbsent := ApplyOpenAIWeeklyReset(pendingPoll, absentMid)
	require.NotNil(t, evAbsent)
	require.Equal(t, "weekly_window_absent", evAbsent.Reason)
	recoveredFirst := build(time.Date(2026, 12, 2, 11, 5, 0, 0, time.UTC), active5hEnd, shiftedEnd7d.Add(-time.Second), 30, 16)
	evRecFirst := ApplyOpenAIWeeklyReset(absentMid, recoveredFirst)
	require.NotNil(t, evRecFirst)
	require.Equal(t, "reading_changed", evRecFirst.Reason)
	require.Equal(t, basePoll[OpenAIWeeklyPeriodStartKey], recoveredFirst[OpenAIWeeklyPeriodStartKey])
	recoveredSecond := build(time.Date(2026, 12, 2, 11, 10, 0, 0, time.UTC), active5hEnd, shiftedEnd7d.Add(-time.Second), 31, 17)
	evRecSecond := ApplyOpenAIWeeklyReset(recoveredFirst, recoveredSecond)
	require.NotNil(t, evRecSecond)
	require.Equal(t, "new_weekly_schedule_confirmed", evRecSecond.Reason)
	require.Equal(t, shiftedEnd7d.Add(-time.Second).Add(-7*24*time.Hour).Format(time.RFC3339Nano), recoveredSecond[OpenAIWeeklyPeriodStartKey])

	// 活跃窗自愈当轮的边界若落在 query_started 与 query_ended 之间，观测账本不得将其标为 Verified=true。
	crossStart := time.Date(2026, 12, 2, 12, 50, 0, 0, time.UTC)
	crossEnd5h := crossStart.Add(5 * time.Hour)
	crossEnd7d := crossStart.Add(7 * 24 * time.Hour)
	crossPrev := build(crossStart.Add(-750*time.Millisecond), crossEnd5h.Add(-time.Second), crossEnd7d.Add(-time.Second), 20, 10)
	require.NotNil(t, ApplyOpenAIWeeklyReset(nil, crossPrev))
	crossPrev[OpenAIWeeklyPeriodStartKey] = staleStart.Format(time.RFC3339)
	crossPrev[OpenAIWeeklyPeriodEndKey] = staleEnd.Format(time.RFC3339)
	crossPrev[OpenAIFiveHourPeriodStartKey] = stale5hStart.Format(time.RFC3339)
	crossPrev[OpenAIFiveHourPeriodEndKey] = stale5hEnd.Format(time.RFC3339)
	crossCurr := build(crossStart.Add(500*time.Millisecond), crossEnd5h, crossEnd7d, 22, 11)
	crossCurr["codex_wham_query_started_at"] = crossStart.Add(-500 * time.Millisecond).Format(time.RFC3339Nano)
	evCross := ApplyOpenAIWeeklyReset(crossPrev, crossCurr)
	require.NotNil(t, evCross)
	require.Equal(t, "new_weekly_schedule_confirmed", evCross.Reason)
	crossObs := BuildOpenAIQuotaObservations(acc, crossCurr)
	require.Len(t, crossObs, 2)
	for _, o := range crossObs {
		require.False(t, o.Verified, "活跃窗 %s 跨界自愈样本不得标为 Verified=true", o.Window)
	}
}
