package service

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
)

const OpenAIWeeklyPeriodStartKey = "codex_wham_7d_period_start"
const OpenAIWeeklyPeriodIDKey = "codex_wham_7d_period_id"
const OpenAIWeeklyPeriodReasonKey = "codex_wham_7d_period_reason"

const weeklyQuotaTrackingKey = "codex_wham_7d_tracking"
const weeklyQuotaIdentityKey = "codex_wham_member_identity"
const OpenAIWeeklyPeriodEndKey = "codex_wham_7d_period_end"

const OpenAIFiveHourPeriodStartKey = "codex_wham_5h_period_start"
const OpenAIFiveHourPeriodEndKey = "codex_wham_5h_period_end"
const OpenAIFiveHourPeriodIDKey = "codex_wham_5h_period_id"
const fiveHourQuotaTrackingKey = "codex_wham_5h_tracking"

// OpenAICreditResetWindowsKey records which main window(s) a redeemed reset
// credit actually cleared ("5h", "7d", "5h,7d", "unknown", or ""), derived once
// at snapshot evaluation time so both the UI reader and observation ledger agree.
const OpenAICreditResetWindowsKey = "codex_wham_credit_reset_windows"
const openAICreditResetWindowsUnknown = "unknown"

// OpenAIIdentityBoundAtKey records the timestamp when an OpenAI OAuth account
// row was rebound to a new upstream identity. Local usage_logs stats and newly
// initialized period boundaries must never reach back before this moment.
const OpenAIIdentityBoundAtKey = "codex_identity_bound_at"

const OpenAIIdleWindowSlackSeconds = 60

// WHAM may retain the scheduled end date after an intervening reset. Keep the
// readings bracketing that change so a later audit can distinguish the observed
// interval from an exact boundary supplied by the upstream schedule.
type weeklyQuotaReading struct {
	ObservedAt            time.Time  `json:"observed_at"`
	QueryStartedAt        *time.Time `json:"query_started_at,omitempty"`
	ResetAt               time.Time  `json:"next_reset_at"`
	WindowSeconds         int        `json:"window_seconds,omitempty"`
	ReportedResetAt       int        `json:"upstream_reset_at,omitempty"`
	ResetAfterSeconds     int        `json:"reset_after_seconds"`
	UsedPercent           float64    `json:"used_percent"`
	Plan                  string     `json:"plan,omitempty"`
	HasFiveHour           bool       `json:"has_five_hour"`
	FiveHourUsedPercent   *float64   `json:"five_hour_used_percent,omitempty"`
	FiveHourResetAt       *time.Time `json:"five_hour_reset_at,omitempty"`
	FiveHourWindowSeconds int        `json:"five_hour_window_seconds,omitempty"`
	WorkspaceMatched      *bool      `json:"workspace_matched,omitempty"`
	MemberMatched         *bool      `json:"member_matched,omitempty"`
	CreditRedeemedAt      string     `json:"credit_redeemed_at,omitempty"`
	CreditWindowsReset    int        `json:"credit_windows_reset,omitempty"`
	CreditResetWindows    string     `json:"credit_reset_windows,omitempty"`
	Identity              string     `json:"identity,omitempty"`
}

type fiveHourQuotaReading struct {
	ObservedAt         time.Time  `json:"observed_at"`
	QueryStartedAt     *time.Time `json:"query_started_at,omitempty"`
	ResetAt            time.Time  `json:"next_reset_at"`
	WindowSeconds      int        `json:"window_seconds,omitempty"`
	ReportedResetAt    int        `json:"upstream_reset_at,omitempty"`
	ResetAfterSeconds  int        `json:"reset_after_seconds"`
	UsedPercent        float64    `json:"used_percent"`
	Plan               string     `json:"plan,omitempty"`
	HasSevenDay        bool       `json:"has_seven_day"`
	WorkspaceMatched   *bool      `json:"workspace_matched,omitempty"`
	MemberMatched      *bool      `json:"member_matched,omitempty"`
	CreditRedeemedAt   string     `json:"credit_redeemed_at,omitempty"`
	CreditWindowsReset int        `json:"credit_windows_reset,omitempty"`
	CreditResetWindows string     `json:"credit_reset_windows,omitempty"`
	Identity           string     `json:"identity,omitempty"`
}

type fiveHourQuotaTracking struct {
	LastValid       *fiveHourQuotaReading `json:"last_valid,omitempty"`
	PendingSchedule *fiveHourQuotaReading `json:"pending_schedule,omitempty"`
	PendingAfter    *time.Time            `json:"pending_after,omitempty"`
	ResetAfter      *time.Time            `json:"reset_after,omitempty"`
	ResetBy         *time.Time            `json:"reset_by,omitempty"`
}

type weeklyQuotaTracking struct {
	LastValid       *weeklyQuotaReading `json:"last_valid,omitempty"`
	LastTier        *weeklyQuotaReading `json:"last_tier,omitempty"`
	PendingSchedule *weeklyQuotaReading `json:"pending_schedule,omitempty"`
	PendingAfter    *time.Time          `json:"pending_after,omitempty"`
	ResetAfter      *time.Time          `json:"reset_after,omitempty"`
	ResetBy         *time.Time          `json:"reset_by,omitempty"`
}

func quotaIdentityMatches(expected, reported string) *bool {
	if expected == "" || reported == "" {
		return nil
	}
	match := expected == reported
	return &match
}

// A fresh snapshot carries a pointer; JSONB readback yields a bool or nil.
func quotaMatchObservation(value any) *bool {
	switch v := value.(type) {
	case bool:
		return &v
	case *bool:
		return v
	default:
		return nil
	}
}

type OpenAIWeeklyReset struct {
	Start         time.Time
	Reason        string
	Source        string
	Previous      *weeklyQuotaReading
	Current       *weeklyQuotaReading
	ObservedAfter *time.Time `json:"observed_after,omitempty"`
	ObservedBy    *time.Time `json:"observed_by,omitempty"`
}

func weeklyQuotaIdentity(account *Account, workspace string) string {
	member := strings.TrimSpace(account.GetChatGPTUserID())
	if workspace == "" || member == "" {
		return ""
	}
	return HashIdempotencyKey(fmt.Sprintf("%t:%q:%q", account.IsChatGPTAccountFedRAMP(), workspace, member))
}

func readWeeklyQuota(extra map[string]any) *weeklyQuotaReading {
	if extra[codexWham7dWindowPresentKey] != true {
		return nil
	}
	at, err := time.Parse(time.RFC3339Nano, codexWhamSnapshotGeneration(extra))
	end := parseSchedulingResetAt(extra["codex_wham_7d_reset_at"])
	used, ok := resolveAccountExtraNumber(extra, codexWham7dUsedPercentKey)
	if err != nil || end == nil || !ok || !(used >= 0 && used <= 100) {
		return nil
	}
	plan, _ := extra["codex_wham_plan_type"].(string)
	hasFiveHour, _ := extra[codexWham5hWindowPresentKey].(bool)
	var fiveHourUsed *float64
	var fiveHourResetAt *time.Time
	var fiveHourWindowSeconds int
	if hasFiveHour {
		if u5, ok5 := resolveAccountExtraNumber(extra, codexWham5hUsedPercentKey); ok5 && u5 >= 0 && u5 <= 100 {
			fiveHourUsed = &u5
		}
		fiveHourResetAt = parseSchedulingResetAt(extra["codex_wham_5h_reset_at"])
		fiveHourWindowSeconds = parseExtraInt(extra["codex_wham_5h_window_seconds"])
	}
	redeemedAt, _ := extra["codex_wham_credit_redeemed_at"].(string)
	resetWindows, _ := extra[OpenAICreditResetWindowsKey].(string)
	identity, _ := extra[weeklyQuotaIdentityKey].(string)
	return &weeklyQuotaReading{
		ObservedAt: at, QueryStartedAt: parseSchedulingResetAt(extra["codex_wham_query_started_at"]), ResetAt: *end, UsedPercent: used, Plan: plan, HasFiveHour: hasFiveHour,
		FiveHourUsedPercent:   fiveHourUsed,
		FiveHourResetAt:       fiveHourResetAt,
		FiveHourWindowSeconds: fiveHourWindowSeconds,
		WindowSeconds:         parseExtraInt(extra["codex_wham_7d_window_seconds"]),
		ReportedResetAt:       parseExtraInt(extra["codex_wham_7d_reported_reset_at"]),
		ResetAfterSeconds:     parseExtraInt(extra["codex_wham_7d_reset_after_seconds"]),
		WorkspaceMatched:      quotaMatchObservation(extra["codex_wham_workspace_matched"]),
		MemberMatched:         quotaMatchObservation(extra["codex_wham_member_matched"]),
		CreditRedeemedAt:      redeemedAt,
		CreditWindowsReset:    parseExtraInt(extra["codex_wham_credit_windows_reset"]),
		CreditResetWindows:    strings.TrimSpace(resetWindows),
		Identity:              identity,
	}
}

func readFiveHourQuota(extra map[string]any) *fiveHourQuotaReading {
	if extra[codexWham5hWindowPresentKey] != true {
		return nil
	}
	at, err := time.Parse(time.RFC3339Nano, codexWhamSnapshotGeneration(extra))
	end := parseSchedulingResetAt(extra["codex_wham_5h_reset_at"])
	used, ok := resolveAccountExtraNumber(extra, codexWham5hUsedPercentKey)
	if err != nil || end == nil || !ok || !(used >= 0 && used <= 100) {
		return nil
	}
	plan, _ := extra["codex_wham_plan_type"].(string)
	hasSevenDay, _ := extra[codexWham7dWindowPresentKey].(bool)
	redeemedAt, _ := extra["codex_wham_credit_redeemed_at"].(string)
	resetWindows, _ := extra[OpenAICreditResetWindowsKey].(string)
	identity, _ := extra[weeklyQuotaIdentityKey].(string)
	return &fiveHourQuotaReading{
		ObservedAt:         at,
		QueryStartedAt:     parseSchedulingResetAt(extra["codex_wham_query_started_at"]),
		ResetAt:            *end,
		WindowSeconds:      parseExtraInt(extra["codex_wham_5h_window_seconds"]),
		ReportedResetAt:    parseExtraInt(extra["codex_wham_5h_reported_reset_at"]),
		ResetAfterSeconds:  parseExtraInt(extra["codex_wham_5h_reset_after_seconds"]),
		UsedPercent:        used,
		Plan:               plan,
		HasSevenDay:        hasSevenDay,
		WorkspaceMatched:   quotaMatchObservation(extra["codex_wham_workspace_matched"]),
		MemberMatched:      quotaMatchObservation(extra["codex_wham_member_matched"]),
		CreditRedeemedAt:   redeemedAt,
		CreditWindowsReset: parseExtraInt(extra["codex_wham_credit_windows_reset"]),
		CreditResetWindows: strings.TrimSpace(resetWindows),
		Identity:           identity,
	}
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func isIdleSlidingWindowReading(used float64, windowSeconds, resetAfterSeconds, reportedResetAt int, observedAt, resetAt time.Time) bool {
	if used != 0 || windowSeconds <= 0 {
		return false
	}
	if resetAfterSeconds > 0 {
		return resetAfterSeconds >= windowSeconds-OpenAIIdleWindowSlackSeconds
	}
	if reportedResetAt > 0 {
		nominal := resetAt.Add(-time.Duration(windowSeconds) * time.Second)
		return absDuration(observedAt.Sub(nominal)) <= time.Duration(OpenAIIdleWindowSlackSeconds)*time.Second
	}
	return false
}

func (r *weeklyQuotaReading) resetObservationAnchor(previousObserved time.Time) time.Time {
	if r != nil && r.QueryStartedAt != nil && !r.QueryStartedAt.After(r.ObservedAt) &&
		(previousObserved.IsZero() || r.QueryStartedAt.After(previousObserved)) {
		return *r.QueryStartedAt
	}
	return r.ObservedAt
}

func (r *fiveHourQuotaReading) resetObservationAnchor(previousObserved time.Time) time.Time {
	if r != nil && r.QueryStartedAt != nil && !r.QueryStartedAt.After(r.ObservedAt) &&
		(previousObserved.IsZero() || r.QueryStartedAt.After(previousObserved)) {
		return *r.QueryStartedAt
	}
	return r.ObservedAt
}

func clampToIdentityBoundAt(start time.Time, boundAt *time.Time, upper time.Time) time.Time {
	if boundAt == nil || boundAt.After(upper) {
		return start
	}
	if start.Before(*boundAt) {
		return *boundAt
	}
	return start
}

func (r *weeklyQuotaReading) nominalDuration() time.Duration {
	if r != nil && r.WindowSeconds > 0 {
		return time.Duration(r.WindowSeconds) * time.Second
	}
	return 7 * 24 * time.Hour
}

func (r *weeklyQuotaReading) clampedNominalStart() time.Time {
	start := r.ResetAt.Add(-r.nominalDuration())
	if start.After(r.ObservedAt) {
		return r.ObservedAt
	}
	return start
}

func (r *weeklyQuotaReading) isIdleSliding() bool {
	if r == nil {
		return false
	}
	return isIdleSlidingWindowReading(r.UsedPercent, r.WindowSeconds, r.ResetAfterSeconds, r.ReportedResetAt, r.ObservedAt, r.ResetAt)
}

func (r *fiveHourQuotaReading) nominalDuration() time.Duration {
	if r != nil && r.WindowSeconds > 0 {
		return time.Duration(r.WindowSeconds) * time.Second
	}
	return 5 * time.Hour
}

func (r *fiveHourQuotaReading) clampedNominalStart() time.Time {
	start := r.ResetAt.Add(-r.nominalDuration())
	if start.After(r.ObservedAt) {
		return r.ObservedAt
	}
	return start
}

func (r *fiveHourQuotaReading) isIdleSliding() bool {
	if r == nil {
		return false
	}
	return isIdleSlidingWindowReading(r.UsedPercent, r.WindowSeconds, r.ResetAfterSeconds, r.ReportedResetAt, r.ObservedAt, r.ResetAt)
}

func (r *fiveHourQuotaReading) identityMismatch() bool {
	return (r.WorkspaceMatched != nil && !*r.WorkspaceMatched) || (r.MemberMatched != nil && !*r.MemberMatched)
}

func sameConfirmedScheduleReading(
	prevObserved, prevReset, currObserved, currReset time.Time,
	prevReportedReset, currReportedReset, prevWindowSec, currWindowSec int,
	prevIdentity, currIdentity string,
	prevWorkspaceMatched, prevMemberMatched, currWorkspaceMatched, currMemberMatched *bool,
) bool {
	if prevReportedReset <= 0 || currReportedReset <= 0 || scheduleShifted(prevReportedReset, currReportedReset) {
		return false
	}
	if prevWindowSec <= 0 || prevWindowSec != currWindowSec {
		return false
	}
	if prevIdentity == "" || currIdentity != prevIdentity ||
		!quotaIdentityConfirmed(prevWorkspaceMatched) || !quotaIdentityConfirmed(prevMemberMatched) ||
		!quotaIdentityConfirmed(currWorkspaceMatched) || !quotaIdentityConfirmed(currMemberMatched) {
		return false
	}
	// 两次采样都必须处于各自上报的有效活跃窗口 [start, reset) 内，防止过期或未开窗排期触发切期。
	windowDur := time.Duration(prevWindowSec) * time.Second
	prevStart := prevReset.Add(-windowDur)
	currStart := currReset.Add(-windowDur)
	return prevReset.After(prevObserved) && !prevStart.After(prevObserved) &&
		currReset.After(currObserved) && !currStart.After(currObserved)
}

func shouldSelfHealStaleWindowBoundary(
	lastObserved, prevObserved, prevReset, currObserved, currReset time.Time,
	prevReportedReset, currReportedReset, prevWindowSec, currWindowSec int,
	prevIdentity, currIdentity string,
	prevWorkspaceMatched, prevMemberMatched, currWorkspaceMatched, currMemberMatched *bool,
	saved, savedEnd *time.Time,
	candidateStart time.Time,
) bool {
	if saved == nil || savedEnd == nil {
		return false
	}
	// 自愈必须基于紧邻上一轮快照的有效样本，避免中间夹杂缺窗等异常轮次后绕过连续确认。
	if lastObserved.IsZero() || !prevObserved.Equal(lastObserved) {
		return false
	}
	if !sameConfirmedScheduleReading(
		prevObserved, prevReset, currObserved, currReset,
		prevReportedReset, currReportedReset, prevWindowSec, currWindowSec,
		prevIdentity, currIdentity,
		prevWorkspaceMatched, prevMemberMatched, currWorkspaceMatched, currMemberMatched,
	) {
		return false
	}
	// 两次连续采样都必须已偏离旧 period_end 超过容差，避免单次越过容差边界就误触发自愈。
	if absDuration(prevReset.Sub(*savedEnd)) <= OpenAIQuotaObservationResetJitter ||
		absDuration(currReset.Sub(*savedEnd)) <= OpenAIQuotaObservationResetJitter {
		return false
	}
	return candidateStart.After(*saved) && !candidateStart.After(currObserved)
}

func scheduleShifted(previousReported, currentReported int) bool {
	if currentReported <= 0 || previousReported <= 0 {
		return false
	}
	diff := currentReported - previousReported
	if diff < 0 {
		diff = -diff
	}
	return diff > int(OpenAIQuotaObservationResetJitter.Seconds())
}

// effectiveTier is derived from a member's WHAM response. Generic Business
// labels need the documented Standard layout to corroborate the tier.
func (r *weeklyQuotaReading) effectiveTier() string {
	if r.Identity == "" || !quotaIdentityConfirmed(r.WorkspaceMatched) || !quotaIdentityConfirmed(r.MemberMatched) {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(r.Plan)) {
	case "team", "business":
		if r.HasFiveHour {
			return "business_standard"
		}
	case "self_serve_business_prolite":
		if !r.HasFiveHour {
			return "business_premium"
		}
	case "free", "go", "plus", "prolite", "pro", "promax", "enterprise", "edu":
		return strings.ToLower(strings.TrimSpace(r.Plan))
	}
	return ""
}

func quotaIdentityConfirmed(match *bool) bool {
	return match != nil && *match
}

func (r *weeklyQuotaReading) changedSince(previous *weeklyQuotaReading) bool {
	return r.UsedPercent != previous.UsedPercent || r.WindowSeconds != previous.WindowSeconds ||
		!r.ResetAt.Equal(previous.ResetAt) || r.ReportedResetAt != previous.ReportedResetAt ||
		r.Plan != previous.Plan || r.HasFiveHour != previous.HasFiveHour || r.CreditRedeemedAt != previous.CreditRedeemedAt ||
		r.CreditWindowsReset != previous.CreditWindowsReset || r.Identity != previous.Identity ||
		!reflect.DeepEqual(r.WorkspaceMatched, previous.WorkspaceMatched) || !reflect.DeepEqual(r.MemberMatched, previous.MemberMatched)
}

func openAICreditResetWindowSetContains(raw, window string) bool {
	for _, part := range strings.Split(raw, ",") {
		if strings.TrimSpace(part) == window {
			return true
		}
	}
	return false
}

// openAICreditResetAppliesToWindow is the single source of truth for deciding
// whether a recorded manual reset credit applies to a given main window ("5h" or "7d").
func openAICreditResetAppliesToWindow(extra map[string]any, window string) bool {
	if len(extra) == 0 || (window != "5h" && window != "7d") {
		return false
	}
	if strings.TrimSpace(optionalExtraString(extra, "codex_wham_credit_redeemed_at")) == "" {
		return false
	}
	if explicit := strings.TrimSpace(optionalExtraString(extra, OpenAICreditResetWindowsKey)); explicit != "" {
		if explicit == openAICreditResetWindowsUnknown {
			return false
		}
		return openAICreditResetWindowSetContains(explicit, window)
	}
	resetCount := parseExtraInt(extra["codex_wham_credit_windows_reset"])
	if resetCount <= 0 {
		return false
	}
	hasFiveHour, _ := extra[codexWham5hWindowPresentKey].(bool)
	if window == "5h" {
		return hasFiveHour && resetCount > 0
	}
	return resetCount > 1 || (!hasFiveHour && resetCount == 1)
}

func resolveOpenAICreditResetWindows(old, updates map[string]any, previous7d, current7d *weeklyQuotaReading, previous5h, current5h *fiveHourQuotaReading) string {
	redeemed := strings.TrimSpace(optionalExtraString(updates, "codex_wham_credit_redeemed_at"))
	resetCount := parseExtraInt(updates["codex_wham_credit_windows_reset"])
	if redeemed == "" || resetCount <= 0 {
		return ""
	}
	if explicit := strings.TrimSpace(optionalExtraString(updates, OpenAICreditResetWindowsKey)); explicit != "" {
		return explicit
	}
	if oldRedeemed := strings.TrimSpace(optionalExtraString(old, "codex_wham_credit_redeemed_at")); oldRedeemed == redeemed {
		if oldExplicit := strings.TrimSpace(optionalExtraString(old, OpenAICreditResetWindowsKey)); oldExplicit != "" {
			return oldExplicit
		}
	}
	has5h, _ := updates[codexWham5hWindowPresentKey].(bool)
	has7d, _ := updates[codexWham7dWindowPresentKey].(bool)
	if resetCount >= 2 && has5h && has7d {
		return "5h,7d"
	}
	if !has5h && has7d {
		return "7d"
	}
	if has5h && !has7d {
		return "5h"
	}
	// Dual-window account with windows_reset == 1: distinguish 7d-only vs 5h-only
	// using pre/post observations so resetting 7d when 5h is already 0% attributes
	// to 7d rather than falsely tagging 5h.
	sevenDayDropped := previous7d != nil && current7d != nil &&
		((previous7d.UsedPercent > 0 && current7d.UsedPercent == 0) || previous7d.UsedPercent-current7d.UsedPercent >= 5)
	fiveHourDropped := previous5h != nil && current5h != nil &&
		((previous5h.UsedPercent > 0 && current5h.UsedPercent == 0) || previous5h.UsedPercent-current5h.UsedPercent >= 5)
	if sevenDayDropped && !fiveHourDropped {
		return "7d"
	}
	if fiveHourDropped && !sevenDayDropped {
		return "5h"
	}
	if previous5h != nil && previous5h.UsedPercent == 0 && previous7d != nil && previous7d.UsedPercent > 0 {
		return "7d"
	}
	if previous7d != nil && previous7d.UsedPercent == 0 && previous5h != nil && previous5h.UsedPercent > 0 {
		return "5h"
	}
	// 双窗均有用量且无唯一可归属下降时显式标记为 unknown，阻止页面与估算账本回退错标 5h。
	return openAICreditResetWindowsUnknown
}

func inheritOpenAIQuotaPeriodID(old, updates map[string]any, idKey, startKey string) {
	if id := strings.TrimSpace(optionalExtraString(old, idKey)); id != "" {
		updates[idKey] = id
	} else if start := strings.TrimSpace(optionalExtraString(old, startKey)); start != "" {
		// Preserve the marker already recorded in observations of this period.
		updates[idKey] = start
	}
}

func updateOpenAIQuotaPeriodID(updates map[string]any, idKey, window, reason string, start, observed time.Time) {
	switch reason {
	case "reset_time_confirmed", "stale_boundary_repaired", "":
		if optionalExtraString(updates, idKey) != "" {
			return
		}
	case "seat_tier_changed", "weekly_identity_changed", "usage_reset_observed":
		// These events may retain the same upstream schedule and boundary.
		updates[idKey] = window + ":reset:" + observed.UTC().Format(time.RFC3339Nano)
		return
	}
	updates[idKey] = window + ":" + start.UTC().Format(time.RFC3339Nano)
}

// ApplyOpenAIWeeklyReset runs with the account row locked. It maintains both
// the 7d and 5h billing period boundaries from a single authoritative snapshot.
func ApplyOpenAIWeeklyReset(old, updates map[string]any) *OpenAIWeeklyReset {
	observed, _ := time.Parse(time.RFC3339Nano, codexWhamSnapshotGeneration(updates))
	lastObserved, _ := time.Parse(time.RFC3339Nano, codexWhamSnapshotGeneration(old))
	inheritOpenAIQuotaPeriodID(old, updates, OpenAIWeeklyPeriodIDKey, OpenAIWeeklyPeriodStartKey)
	inheritOpenAIQuotaPeriodID(old, updates, OpenAIFiveHourPeriodIDKey, OpenAIFiveHourPeriodStartKey)
	if reason, ok := old[OpenAIWeeklyPeriodReasonKey]; ok {
		updates[OpenAIWeeklyPeriodReasonKey] = reason
	}
	if !observed.After(lastObserved) {
		updates[OpenAIWeeklyPeriodStartKey] = old[OpenAIWeeklyPeriodStartKey]
		if old != nil {
			if v, ok := old[OpenAIWeeklyPeriodEndKey]; ok {
				updates[OpenAIWeeklyPeriodEndKey] = v
			}
			if v, ok := old[OpenAIFiveHourPeriodStartKey]; ok {
				updates[OpenAIFiveHourPeriodStartKey] = v
			}
			if v, ok := old[OpenAIFiveHourPeriodEndKey]; ok {
				updates[OpenAIFiveHourPeriodEndKey] = v
			}
		}
		return nil
	}
	var tracking weeklyQuotaTracking
	if raw, ok := old[weeklyQuotaTrackingKey].(string); ok {
		_ = json.Unmarshal([]byte(raw), &tracking)
	}
	var tracking5h fiveHourQuotaTracking
	if raw, ok := old[fiveHourQuotaTrackingKey].(string); ok {
		_ = json.Unmarshal([]byte(raw), &tracking5h)
	}

	previous := tracking.LastValid
	if previous == nil {
		previous = readWeeklyQuota(old)
	}
	previous5h := tracking5h.LastValid
	if previous5h == nil {
		previous5h = readFiveHourQuota(old)
	}

	current := readWeeklyQuota(updates)
	current5h := readFiveHourQuota(updates)
	resolvedResetWindows := resolveOpenAICreditResetWindows(old, updates, previous, current, previous5h, current5h)
	if resolvedResetWindows != "" {
		updates[OpenAICreditResetWindowsKey] = resolvedResetWindows
		if current != nil {
			current.CreditResetWindows = resolvedResetWindows
		}
		if current5h != nil {
			current5h.CreditResetWindows = resolvedResetWindows
		}
	} else {
		updates[OpenAICreditResetWindowsKey] = ""
	}

	if tracking.LastTier == nil && previous != nil && previous.effectiveTier() != "" {
		tracking.LastTier = previous
	}
	saved := parseSchedulingResetAt(old[OpenAIWeeklyPeriodStartKey])
	savedPeriodEnd := parseSchedulingResetAt(old[OpenAIWeeklyPeriodEndKey])
	identityBoundAt := parseSchedulingResetAt(updates[OpenAIIdentityBoundAtKey])
	if identityBoundAt == nil {
		identityBoundAt = parseSchedulingResetAt(old[OpenAIIdentityBoundAtKey])
		if identityBoundAt != nil {
			updates[OpenAIIdentityBoundAtKey] = old[OpenAIIdentityBoundAtKey]
		}
	}
	updates[OpenAIWeeklyPeriodStartKey] = old[OpenAIWeeklyPeriodStartKey]
	if old != nil {
		if v, ok := old[OpenAIWeeklyPeriodEndKey]; ok {
			updates[OpenAIWeeklyPeriodEndKey] = v
		}
	}

	var weeklyEvent *OpenAIWeeklyReset
	if current == nil {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.LastValid = previous
		storeWeeklyQuotaTracking(updates, tracking)
		if previous != nil && old[codexWham7dWindowPresentKey] == true && updates[codexWham7dWindowPresentKey] == false {
			weeklyEvent = &OpenAIWeeklyReset{Reason: "weekly_window_absent", Source: "upstream_observation", Previous: previous}
		}
		applyOpenAIFiveHourPeriod(old, updates, previous5h, current5h, &tracking5h, weeklyEvent, identityBoundAt, lastObserved)
		return weeklyEvent
	}

	event := &OpenAIWeeklyReset{Previous: previous, Current: current}
	if current.identityMismatch() {
		event.Reason, event.Source = "weekly_identity_mismatched", "upstream_observation"
		applyOpenAIFiveHourPeriod(old, updates, previous5h, current5h, &tracking5h, event, identityBoundAt, lastObserved)
		return event
	}
	if previous != nil && current.Identity != "" && previous.Identity != "" && current.Identity != previous.Identity {
		tracking = weeklyQuotaTracking{LastValid: current}
		if current.effectiveTier() != "" {
			tracking.LastTier = current
		}
		storeWeeklyQuotaTracking(updates, tracking)
		boundAt := current.resetObservationAnchor(previous.ObservedAt)
		if identityBoundAt == nil || boundAt.After(*identityBoundAt) {
			identityBoundAt = &boundAt
			updates[OpenAIIdentityBoundAtKey] = boundAt.UTC().Format(time.RFC3339Nano)
		}
		freshStart := clampToIdentityBoundAt(current.clampedNominalStart(), identityBoundAt, current.ObservedAt)
		updates[OpenAIWeeklyPeriodStartKey] = freshStart.UTC().Format(time.RFC3339Nano)
		updates[OpenAIWeeklyPeriodEndKey] = current.ResetAt.UTC().Format(time.RFC3339Nano)
		event.Start = freshStart
		event.Reason, event.Source = "weekly_identity_changed", "upstream_observation"
		updates[OpenAIWeeklyPeriodReasonKey] = event.Reason
		updateOpenAIQuotaPeriodID(updates, OpenAIWeeklyPeriodIDKey, "7d", event.Reason, freshStart, current.ObservedAt)
		applyOpenAIFiveHourPeriod(old, updates, previous5h, current5h, &tracking5h, event, identityBoundAt, lastObserved)
		return event
	}

	// Idle sliding continuation: WHAM slides reset_at = now + 7d on every poll
	// while used_percent == 0. Keep the boundary aligned with the sliding anchor
	// without emitting noisy reading_changed audit rows on every poll.
	if previous != nil && previous.isIdleSliding() && current.isIdleSliding() &&
		previous.Identity == current.Identity &&
		current.effectiveTier() == previous.effectiveTier() &&
		current.Plan == previous.Plan &&
		current.HasFiveHour == previous.HasFiveHour &&
		current.WindowSeconds == previous.WindowSeconds &&
		(current.CreditRedeemedAt == previous.CreditRedeemedAt || !openAICreditResetAppliesToWindow(updates, "7d")) {
		start := current.clampedNominalStart()
		if saved != nil && start.Before(*saved) {
			start = *saved
		}
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		tracking.LastValid = current
		if current.effectiveTier() != "" {
			tracking.LastTier = current
		}
		storeWeeklyQuotaTracking(updates, tracking)
		updates[OpenAIWeeklyPeriodStartKey] = start.UTC().Format(time.RFC3339Nano)
		updates[OpenAIWeeklyPeriodEndKey] = current.ResetAt.UTC().Format(time.RFC3339Nano)
		updateOpenAIQuotaPeriodID(updates, OpenAIWeeklyPeriodIDKey, "7d", "", start, current.ObservedAt)
		// One-time self-heal if saved period_start was stuck in an older cycle.
		if saved == nil || previous.clampedNominalStart().After(saved.Add(time.Duration(OpenAIIdleWindowSlackSeconds)*time.Second)) {
			event.Start = start
			event.Reason, event.Source = "idle_window_reset", "upstream_weekly_schedule"
			updates[OpenAIWeeklyPeriodReasonKey] = event.Reason
			applyOpenAIFiveHourPeriod(old, updates, previous5h, current5h, &tracking5h, event, identityBoundAt, lastObserved)
			return event
		}
		applyOpenAIFiveHourPeriod(old, updates, previous5h, current5h, &tracking5h, nil, identityBoundAt, lastObserved)
		return nil
	}

	boundary := selectWeeklyQuotaBoundary(previous, current, saved, savedPeriodEnd, identityBoundAt, lastObserved, &tracking, event)
	tracking.LastValid = current
	if current.effectiveTier() != "" {
		tracking.LastTier = current
	}
	storeWeeklyQuotaTracking(updates, tracking)
	if boundary {
		event.Start = clampToIdentityBoundAt(event.Start, identityBoundAt, current.ObservedAt)
		updates[OpenAIWeeklyPeriodStartKey] = event.Start.UTC().Format(time.RFC3339Nano)
		updates[OpenAIWeeklyPeriodEndKey] = current.ResetAt.UTC().Format(time.RFC3339Nano)
		updates[OpenAIWeeklyPeriodReasonKey] = event.Reason
		periodReason := event.Reason
		if event.Reason == "new_weekly_schedule_confirmed" && event.ObservedAfter == nil {
			periodReason = "stale_boundary_repaired"
		}
		updateOpenAIQuotaPeriodID(updates, OpenAIWeeklyPeriodIDKey, "7d", periodReason, event.Start, current.ObservedAt)
		applyOpenAIFiveHourPeriod(old, updates, previous5h, current5h, &tracking5h, event, identityBoundAt, lastObserved)
		return event
	}
	applyOpenAIFiveHourPeriod(old, updates, previous5h, current5h, &tracking5h, nil, identityBoundAt, lastObserved)
	if previous == nil || current.changedSince(previous) {
		event.Reason, event.Source = "reading_changed", "existing_boundary"
		if saved != nil {
			event.Start = *saved
		}
		return event
	}
	return nil
}

func applyOpenAIFiveHourPeriod(
	old, updates map[string]any,
	previous, current *fiveHourQuotaReading,
	tracking *fiveHourQuotaTracking,
	weeklyEvent *OpenAIWeeklyReset,
	identityBoundAt *time.Time,
	lastObserved time.Time,
) {
	saved := parseSchedulingResetAt(old[OpenAIFiveHourPeriodStartKey])
	savedEnd := parseSchedulingResetAt(old[OpenAIFiveHourPeriodEndKey])
	if old != nil {
		if v, ok := old[OpenAIFiveHourPeriodStartKey]; ok {
			updates[OpenAIFiveHourPeriodStartKey] = v
		}
		if v, ok := old[OpenAIFiveHourPeriodEndKey]; ok {
			updates[OpenAIFiveHourPeriodEndKey] = v
		}
	}
	if current == nil {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		tracking.LastValid = previous
		storeFiveHourQuotaTracking(updates, *tracking)
		return
	}
	if current.identityMismatch() {
		return
	}
	if previous != nil && current.Identity != "" && previous.Identity != "" && current.Identity != previous.Identity {
		*tracking = fiveHourQuotaTracking{LastValid: current}
		storeFiveHourQuotaTracking(updates, *tracking)
		freshStart := clampToIdentityBoundAt(current.clampedNominalStart(), identityBoundAt, current.ObservedAt)
		updates[OpenAIFiveHourPeriodStartKey] = freshStart.UTC().Format(time.RFC3339Nano)
		updates[OpenAIFiveHourPeriodEndKey] = current.ResetAt.UTC().Format(time.RFC3339Nano)
		updateOpenAIQuotaPeriodID(updates, OpenAIFiveHourPeriodIDKey, "5h", "weekly_identity_changed", freshStart, current.ObservedAt)
		return
	}

	// Idle sliding 5h continuation.
	if previous != nil && previous.isIdleSliding() && current.isIdleSliding() &&
		(weeklyEvent == nil || weeklyEvent.Reason != "seat_tier_changed") &&
		previous.Identity == current.Identity &&
		previous.Plan == current.Plan &&
		current.WindowSeconds == previous.WindowSeconds &&
		(current.CreditRedeemedAt == previous.CreditRedeemedAt || !openAICreditResetAppliesToWindow(updates, "5h")) {
		start := clampToIdentityBoundAt(current.clampedNominalStart(), identityBoundAt, current.ObservedAt)
		if saved != nil && start.Before(*saved) {
			start = *saved
		}
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		tracking.LastValid = current
		storeFiveHourQuotaTracking(updates, *tracking)
		updates[OpenAIFiveHourPeriodStartKey] = start.UTC().Format(time.RFC3339Nano)
		updates[OpenAIFiveHourPeriodEndKey] = current.ResetAt.UTC().Format(time.RFC3339Nano)
		updateOpenAIQuotaPeriodID(updates, OpenAIFiveHourPeriodIDKey, "5h", "", start, current.ObservedAt)
		return
	}

	start, reason := selectFiveHourQuotaBoundary(previous, current, saved, savedEnd, identityBoundAt, lastObserved, tracking, weeklyEvent)
	tracking.LastValid = current
	storeFiveHourQuotaTracking(updates, *tracking)
	if reason != "" {
		start = clampToIdentityBoundAt(start, identityBoundAt, current.ObservedAt)
		updates[OpenAIFiveHourPeriodStartKey] = start.UTC().Format(time.RFC3339Nano)
		updates[OpenAIFiveHourPeriodEndKey] = current.ResetAt.UTC().Format(time.RFC3339Nano)
		updateOpenAIQuotaPeriodID(updates, OpenAIFiveHourPeriodIDKey, "5h", reason, start, current.ObservedAt)
	}
}

func selectFiveHourQuotaBoundary(
	previous, current *fiveHourQuotaReading,
	saved, savedEnd, identityBoundAt *time.Time,
	lastObserved time.Time,
	tracking *fiveHourQuotaTracking,
	weeklyEvent *OpenAIWeeklyReset,
) (time.Time, string) {
	nominal := clampToIdentityBoundAt(current.clampedNominalStart(), identityBoundAt, current.ObservedAt)
	if saved == nil {
		return nominal, "first_observation"
	}
	if previous == nil || previous.identityMismatch() {
		return time.Time{}, ""
	}

	newSchedule := scheduleShifted(previous.ReportedResetAt, current.ReportedResetAt) && current.WindowSeconds > 0
	rawStart := current.ResetAt.Add(-current.nominalDuration())
	inObservedGap := newSchedule && rawStart.After(previous.ObservedAt) && !rawStart.After(current.ObservedAt) && rawStart.After(*saved)

	if weeklyEvent != nil && weeklyEvent.Reason == "seat_tier_changed" {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		start := nominal
		if weeklyEvent.Start.After(start) && !weeklyEvent.Start.After(current.ObservedAt) {
			start = weeklyEvent.Start
		}
		if start.Before(*saved) {
			start = current.ObservedAt
		}
		return start, "seat_tier_changed"
	}

	if newSchedule && tracking.ResetAfter != nil && tracking.ResetBy != nil &&
		rawStart.After(*tracking.ResetAfter) && !rawStart.After(*tracking.ResetBy) {
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		return rawStart, "reset_time_confirmed"
	}

	rolloverAnchor := previous.ResetAt
	if savedEnd != nil && savedEnd.Before(rolloverAnchor) {
		rolloverAnchor = *savedEnd
	}
	if newSchedule && !rawStart.Before(rolloverAnchor) && !rawStart.After(current.ObservedAt) && rawStart.After(*saved) {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		return rawStart, "window_rollover"
	}

	if receipt := confirmedFiveHourQuotaReceipt(previous, current, *saved); receipt != nil {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		return *receipt, "weekly_credit_redeemed"
	}

	if current.isIdleSliding() && (previous.UsedPercent > 0 || (newSchedule && nominal.After(*saved))) {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		if nominal.Before(*saved) {
			return current.ObservedAt, "idle_window_reset"
		}
		return nominal, "idle_window_reset"
	}

	if previous.isIdleSliding() && !current.isIdleSliding() && inObservedGap {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		return rawStart, "window_activated"
	}

	if inObservedGap && current.UsedPercent < previous.UsedPercent {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		return rawStart, "usage_reset_observed"
	}

	if !newSchedule && previous.UsedPercent > 0 && current.UsedPercent == 0 {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = &previous.ObservedAt, &current.ObservedAt
		return current.resetObservationAnchor(previous.ObservedAt), "usage_reset_observed"
	}

	if pending := tracking.PendingSchedule; pending != nil && sameConfirmedScheduleReading(
		pending.ObservedAt, pending.ResetAt, current.ObservedAt, current.ResetAt,
		pending.ReportedResetAt, current.ReportedResetAt, pending.WindowSeconds, current.WindowSeconds,
		pending.Identity, current.Identity,
		pending.WorkspaceMatched, pending.MemberMatched, current.WorkspaceMatched, current.MemberMatched,
	) && rawStart.After(*saved) && !rawStart.After(current.ObservedAt) {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		return rawStart, "new_weekly_schedule_confirmed"
	}

	// Self-heal a persisted 5h boundary whose saved period_end no longer matches
	// two consecutive verified active readings on a stable upstream schedule.
	if shouldSelfHealStaleWindowBoundary(
		lastObserved, previous.ObservedAt, previous.ResetAt, current.ObservedAt, current.ResetAt,
		previous.ReportedResetAt, current.ReportedResetAt, previous.WindowSeconds, current.WindowSeconds,
		previous.Identity, current.Identity,
		previous.WorkspaceMatched, previous.MemberMatched, current.WorkspaceMatched, current.MemberMatched,
		saved, savedEnd, rawStart,
	) {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		return rawStart, "stale_boundary_repaired"
	}

	tracking.PendingSchedule, tracking.PendingAfter = nil, nil
	if inObservedGap {
		tracking.PendingSchedule, tracking.PendingAfter = current, &previous.ObservedAt
	}
	return time.Time{}, ""
}

func confirmedFiveHourQuotaReceipt(previous, current *fiveHourQuotaReading, start time.Time) *time.Time {
	receipt := parseSchedulingResetAt(current.CreditRedeemedAt)
	if receipt == nil || !receipt.After(start) || receipt.After(current.ObservedAt) ||
		current.Identity == "" || current.Identity != previous.Identity ||
		!quotaIdentityConfirmed(current.WorkspaceMatched) || !quotaIdentityConfirmed(current.MemberMatched) ||
		!quotaIdentityConfirmed(previous.WorkspaceMatched) || !quotaIdentityConfirmed(previous.MemberMatched) {
		return nil
	}
	if current.CreditResetWindows != "" {
		if openAICreditResetWindowSetContains(current.CreditResetWindows, "5h") {
			return receipt
		}
		return nil
	}
	if current.CreditWindowsReset >= 2 || !current.HasSevenDay {
		return receipt
	}
	if current.CreditWindowsReset == 1 && (current.UsedPercent < previous.UsedPercent || (previous.UsedPercent > 0 && current.UsedPercent == 0)) {
		return receipt
	}
	return nil
}

func (r *weeklyQuotaReading) identityMismatch() bool {
	return (r.WorkspaceMatched != nil && !*r.WorkspaceMatched) || (r.MemberMatched != nil && !*r.MemberMatched)
}

func storeWeeklyQuotaTracking(updates map[string]any, tracking weeklyQuotaTracking) {
	// All values originate from validated readings and are JSON primitives.
	encoded, err := json.Marshal(tracking)
	if err == nil {
		updates[weeklyQuotaTrackingKey] = string(encoded)
	}
}

func storeFiveHourQuotaTracking(updates map[string]any, tracking fiveHourQuotaTracking) {
	encoded, err := json.Marshal(tracking)
	if err == nil {
		updates[fiveHourQuotaTrackingKey] = string(encoded)
	}
}

func selectWeeklyQuotaBoundary(previous, current *weeklyQuotaReading, saved, savedPeriodEnd, identityBoundAt *time.Time, lastObserved time.Time, tracking *weeklyQuotaTracking, event *OpenAIWeeklyReset) bool {
	if saved == nil {
		event.Start, event.Reason, event.Source = clampToIdentityBoundAt(current.clampedNominalStart(), identityBoundAt, current.ObservedAt), "first_observation", "initial_schedule_estimate"
		return true
	}
	if previous == nil || previous.identityMismatch() {
		return false
	}

	newSchedule := scheduleShifted(previous.ReportedResetAt, current.ReportedResetAt) && current.WindowSeconds > 0
	start := current.ResetAt.Add(-current.nominalDuration())
	nominal := current.clampedNominalStart()
	inObservedGap := newSchedule && start.After(previous.ObservedAt) && !start.After(current.ObservedAt) && start.After(*saved)

	if newSchedule && tracking.ResetAfter != nil && tracking.ResetBy != nil &&
		start.After(*tracking.ResetAfter) && !start.After(*tracking.ResetBy) {
		event.Start, event.Reason, event.Source = start, "reset_time_confirmed", "upstream_weekly_schedule"
		event.ObservedAfter, event.ObservedBy = tracking.ResetAfter, tracking.ResetBy
		tracking.ResetAfter, tracking.ResetBy = nil, nil
		return true
	}

	rolloverAnchor := previous.ResetAt
	if savedPeriodEnd != nil && savedPeriodEnd.Before(rolloverAnchor) {
		rolloverAnchor = *savedPeriodEnd
	}

	if lastTier := tracking.LastTier; lastTier != nil && lastTier.Identity == current.Identity &&
		current.effectiveTier() != "" && current.effectiveTier() != lastTier.effectiveTier() {
		event.Previous = lastTier
		event.ObservedAfter, event.ObservedBy = &lastTier.ObservedAt, &current.ObservedAt
		var fiveHourCandidate *time.Time
		// 从无 5h 套餐切入带 5h 套餐时，若新 5h 窗口起点落在两次观测间隙内，
		// 说明新套餐最迟在 5h 开窗时已生效，采用更早时刻避免漏记切换间隙内的新周期消耗。
		if !lastTier.HasFiveHour && current.HasFiveHour && current.FiveHourResetAt != nil {
			fiveHourDur := time.Duration(current.FiveHourWindowSeconds) * time.Second
			if fiveHourDur <= 0 {
				fiveHourDur = 5 * time.Hour
			}
			if candidate := current.FiveHourResetAt.Add(-fiveHourDur); candidate.After(lastTier.ObservedAt) && !candidate.After(current.ObservedAt) && candidate.After(*saved) {
				fiveHourCandidate = &candidate
			}
		}
		if newSchedule && start.After(lastTier.ObservedAt) && !start.After(current.ObservedAt) && start.After(*saved) {
			if fiveHourCandidate != nil && fiveHourCandidate.Before(start) {
				start = *fiveHourCandidate
			}
			event.Start, event.Reason, event.Source = start, "seat_tier_changed", "upstream_weekly_schedule"
		} else {
			tierStart := current.ObservedAt
			if fiveHourCandidate != nil {
				tierStart = *fiveHourCandidate
			}
			event.Start, event.Reason, event.Source = tierStart, "seat_tier_changed", "first_confirmed_tier_observation"
			tracking.ResetAfter, tracking.ResetBy = event.ObservedAfter, event.ObservedBy
		}
	} else if newSchedule && !start.Before(rolloverAnchor) && !start.After(current.ObservedAt) && start.After(*saved) {
		event.Start, event.Reason, event.Source = start, "window_rollover", "upstream_weekly_schedule"
	} else if receipt := confirmedWeeklyQuotaReceipt(previous, current, *saved); receipt != nil {
		event.Start, event.Reason, event.Source = *receipt, "weekly_credit_redeemed", "credit_redeemed_at"
	} else if current.isIdleSliding() && (previous.UsedPercent > 0 || (newSchedule && nominal.After(*saved))) {
		idleStart := nominal
		if idleStart.Before(*saved) {
			idleStart = current.ObservedAt
		}
		event.Start, event.Reason, event.Source = idleStart, "idle_window_reset", "upstream_weekly_schedule"
	} else if previous.isIdleSliding() && !current.isIdleSliding() && inObservedGap {
		event.Start, event.Reason, event.Source = start, "window_activated", "upstream_weekly_schedule"
	} else if inObservedGap && current.UsedPercent < previous.UsedPercent {
		event.Start, event.Reason, event.Source = start, "usage_reset_observed", "upstream_weekly_schedule"
	} else if !newSchedule && previous.UsedPercent > 0 && current.UsedPercent == 0 {
		event.Start, event.Reason, event.Source = current.resetObservationAnchor(previous.ObservedAt), "usage_reset_observed", "first_observation_after_reset"
		event.ObservedAfter, event.ObservedBy = &previous.ObservedAt, &current.ObservedAt
		tracking.ResetAfter, tracking.ResetBy = event.ObservedAfter, event.ObservedBy
	} else if pending := tracking.PendingSchedule; pending != nil && sameConfirmedScheduleReading(
		pending.ObservedAt, pending.ResetAt, current.ObservedAt, current.ResetAt,
		pending.ReportedResetAt, current.ReportedResetAt, pending.WindowSeconds, current.WindowSeconds,
		pending.Identity, current.Identity,
		pending.WorkspaceMatched, pending.MemberMatched, current.WorkspaceMatched, current.MemberMatched,
	) && start.After(*saved) && !start.After(current.ObservedAt) {
		event.Start, event.Reason, event.Source = start, "new_weekly_schedule_confirmed", "upstream_weekly_schedule"
		event.ObservedAfter, event.ObservedBy = tracking.PendingAfter, &pending.ObservedAt
	} else if shouldSelfHealStaleWindowBoundary(
		lastObserved, previous.ObservedAt, previous.ResetAt, current.ObservedAt, current.ResetAt,
		previous.ReportedResetAt, current.ReportedResetAt, previous.WindowSeconds, current.WindowSeconds,
		previous.Identity, current.Identity,
		previous.WorkspaceMatched, previous.MemberMatched, current.WorkspaceMatched, current.MemberMatched,
		saved, savedPeriodEnd, start,
	) {
		// 历史遗留边界写侧自愈：当连续两次身份已核实且处于有效窗内的采样已稳定落在新周期，
		// 而库内保存的 period_end 仍停留在旧周期时，将边界一次性对齐到当前周期起点。
		event.Start, event.Reason, event.Source = start, "new_weekly_schedule_confirmed", "upstream_weekly_schedule"
	} else {
		tracking.PendingSchedule, tracking.PendingAfter = nil, nil
		if inObservedGap && previous.ReportedResetAt > 0 {
			tracking.PendingSchedule, tracking.PendingAfter = current, &previous.ObservedAt
		}
		return false
	}
	tracking.PendingSchedule, tracking.PendingAfter = nil, nil
	if event.Source != "first_confirmed_tier_observation" && event.Source != "first_observation_after_reset" {
		tracking.ResetAfter, tracking.ResetBy = nil, nil
	}
	return true
}

func confirmedWeeklyQuotaReceipt(previous, current *weeklyQuotaReading, start time.Time) *time.Time {
	receipt := parseSchedulingResetAt(current.CreditRedeemedAt)
	if receipt == nil || !receipt.After(start) || receipt.After(current.ObservedAt) ||
		current.Identity == "" || current.Identity != previous.Identity ||
		!quotaIdentityConfirmed(current.WorkspaceMatched) || !quotaIdentityConfirmed(current.MemberMatched) ||
		!quotaIdentityConfirmed(previous.WorkspaceMatched) || !quotaIdentityConfirmed(previous.MemberMatched) {
		return nil
	}
	if current.CreditResetWindows != "" {
		if openAICreditResetWindowSetContains(current.CreditResetWindows, "7d") {
			return receipt
		}
		return nil
	}
	// Fallback when CreditResetWindows was not pre-resolved.
	if previous.HasFiveHour && current.HasFiveHour && current.CreditWindowsReset >= 2 {
		return receipt
	}
	if !previous.HasFiveHour && !current.HasFiveHour && current.CreditWindowsReset >= 1 {
		return receipt
	}
	return nil
}
