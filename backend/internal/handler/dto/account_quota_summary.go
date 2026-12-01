package dto

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/redact"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

var allowedSummaryCurrencies = map[string]struct{}{
	"USD":     {},
	"CNY":     {},
	"EUR":     {},
	"GBP":     {},
	"JPY":     {},
	"HKD":     {},
	"CREDITS": {},
}

var allowedSummaryWindowNames = map[string]string{
	"5h":      "5h",
	"7d":      "7d",
	"30d":     "30d",
	"weekly":  "weekly",
	"monthly": "monthly",
	"daily":   "daily",
	"total":   "total",
	"quota":   "quota",
}

// AccountQuotaSummary 是面向管理员和受限管理密钥的极简脱敏账号额度与花费视图。
// 采用白名单构造：credentials、extra 原文、notes、error_message、代理与上游内部 ID 均不进入响应。
type AccountQuotaSummary struct {
	ID               int64                    `json:"id"`
	Name             string                   `json:"name"`
	Email            string                   `json:"email,omitempty"`
	Platform         string                   `json:"platform"`
	Type             string                   `json:"type"`
	GroupIDs         []int64                  `json:"group_ids"`
	Status           string                   `json:"status"`
	Schedulable      bool                     `json:"schedulable"`
	Available        bool                     `json:"available"`
	RateLimitResetAt *time.Time               `json:"rate_limit_reset_at"`
	ExpiresAt        *time.Time               `json:"expires_at"`
	Quota            AccountQuotaSummaryQuota `json:"quota"`
	Spend            AccountQuotaSummarySpend `json:"spend"`
}

// AccountQuotaSummaryQuota 统一归一化各平台的窗口百分比与金额/余额额度。
type AccountQuotaSummaryQuota struct {
	Windows   []AccountQuotaWindow  `json:"windows"`
	Balances  []AccountQuotaBalance `json:"balances"`
	UpdatedAt *time.Time            `json:"updated_at"`
}

// AccountQuotaWindow 表示单个周期窗口的使用百分比与重置时间。
type AccountQuotaWindow struct {
	Name             string     `json:"name"`
	Scope            string     `json:"scope,omitempty"`
	UsedPercent      float64    `json:"used_percent"`
	RemainingPercent float64    `json:"remaining_percent"`
	ResetAt          *time.Time `json:"reset_at"`
}

// AccountQuotaBalance 表示金额限额或余额项（API Key 配额、DeepSeek 余额、Grok 预付/月度、Antigravity Credits）。
type AccountQuotaBalance struct {
	Scope       string     `json:"scope,omitempty"`
	Currency    string     `json:"currency"`
	Limit       *float64   `json:"limit,omitempty"`
	Used        *float64   `json:"used,omitempty"`
	Remaining   *float64   `json:"remaining,omitempty"`
	UsedPercent *float64   `json:"used_percent,omitempty"`
	ResetAt     *time.Time `json:"reset_at,omitempty"`
}

// AccountQuotaSummarySpend 表示指定统计窗口内的本地请求、Token 与花费（账号口径 USD）。
type AccountQuotaSummarySpend struct {
	Window   string  `json:"window"`
	Requests int64   `json:"requests"`
	Tokens   int64   `json:"tokens"`
	CostUSD  float64 `json:"cost_usd"`
}

// AccountQuotaSummaryInput 汇总单个账号的各类数据源用于构造脱敏视图。
type AccountQuotaSummaryInput struct {
	Account     *service.Account
	GroupIDs    []int64
	Usage       *service.UsageInfo
	CNQuota     *service.CNProviderQuotaProbeResult
	CNBalance   *service.CNProviderBalanceResult
	Spend       *service.WindowStats
	SpendWindow string
	Now         time.Time
}

// AccountQuotaSummaryFromService 将服务层账号及用量快照投影为脱敏白名单摘要。
func AccountQuotaSummaryFromService(in AccountQuotaSummaryInput) *AccountQuotaSummary {
	a := in.Account
	if a == nil {
		return nil
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	groupIDs := in.GroupIDs
	if groupIDs == nil {
		groupIDs = a.GroupIDs
	}
	copiedGroups := make([]int64, len(groupIDs))
	copy(copiedGroups, groupIDs)

	rawEmail, structuredEmail := resolveRawAccountEmail(a)
	maskedEmail := redact.MaskEmail(rawEmail)
	nameToMask := a.Name
	if structuredEmail && rawEmail != "" && maskedEmail != "" {
		nameToMask = strings.ReplaceAll(nameToMask, rawEmail, maskedEmail)
	}
	maskedName := redact.MaskAccountText(nameToMask)

	quota := AccountQuotaSummaryQuota{
		Windows:  make([]AccountQuotaWindow, 0),
		Balances: make([]AccountQuotaBalance, 0),
	}

	var updatedAt *time.Time
	updateTimestamp := func(t *time.Time) {
		if t == nil || t.IsZero() {
			return
		}
		utc := t.UTC()
		if updatedAt == nil || utc.After(*updatedAt) {
			updatedAt = &utc
		}
	}

	// 1. 海外平台 / OAuth / SetupToken / Antigravity / Grok 窗口与余额
	if in.Usage != nil {
		prevW, prevB := len(quota.Windows), len(quota.Balances)
		appendUsageWindows(&quota.Windows, in.Usage, now)
		appendUsageBalances(&quota.Balances, in.Usage)
		if len(quota.Windows) > prevW || len(quota.Balances) > prevB {
			updateTimestamp(resolveUsageObservedAt(in.Usage))
		}
	}

	// 2. 国产供应商 Coding Plan（智谱）窗口
	if in.CNQuota != nil && len(in.CNQuota.Tiers) > 0 {
		prevW := len(quota.Windows)
		for _, tier := range in.CNQuota.Tiers {
			if w, ok := makePercentWindow(sanitizeWindowName(tier.Window), "", tier.UsedPercent, parseOptionalTime(tier.ResetAt), now); ok {
				quota.Windows = append(quota.Windows, w)
			}
		}
		if len(quota.Windows) > prevW && in.CNQuota.FetchedAt > 0 {
			ts := time.Unix(in.CNQuota.FetchedAt, 0).UTC()
			updateTimestamp(&ts)
		}
	} else if domain.IsCNProviderPlatform(a.Platform) && a.IsCodingPlan() {
		appendCNQuotaFromExtra(&quota.Windows, a.Platform, a.Extra, now, updateTimestamp)
	}

	// 3. 国产供应商按量余额（DeepSeek 等）
	cnBalanceUnavailable := false
	if in.CNBalance != nil && in.CNBalance.Success {
		prevB := len(quota.Balances)
		appendCNBalanceResult(&quota.Balances, in.CNBalance)
		if !in.CNBalance.Available {
			cnBalanceUnavailable = true
		}
		if len(quota.Balances) > prevB && in.CNBalance.FetchedAt > 0 {
			ts := time.Unix(in.CNBalance.FetchedAt, 0).UTC()
			updateTimestamp(&ts)
		}
	} else if domain.IsCNProviderPlatform(a.Platform) && !a.IsCodingPlan() {
		if avail, hasAvail := appendCNBalanceFromExtra(&quota.Balances, a.Platform, a.Extra, updateTimestamp); hasAvail && !avail {
			cnBalanceUnavailable = true
		}
	}

	// 4. API Key / Bedrock / ServiceAccount 本地配额
	if a.SupportsAccountQuota() {
		appendLocalAccountQuotaBalances(&quota.Balances, a)
	}

	quota.UpdatedAt = updatedAt

	spendWindow := in.SpendWindow
	if spendWindow == "" {
		spendWindow = "today"
	}
	spend := AccountQuotaSummarySpend{Window: spendWindow}
	if in.Spend != nil {
		spend.Requests = in.Spend.Requests
		spend.Tokens = in.Spend.Tokens
		if cost, ok := safeRoundFloat(in.Spend.Cost, 4); ok {
			spend.CostUSD = cost
		}
	}

	var rateLimitResetAt *time.Time
	if a.RateLimitResetAt != nil && a.RateLimitResetAt.After(now) {
		t := a.RateLimitResetAt.UTC()
		rateLimitResetAt = &t
	}
	var expiresAt *time.Time
	if a.ExpiresAt != nil {
		t := a.ExpiresAt.UTC()
		expiresAt = &t
	}

	available := computeAccountAvailable(a, in.Usage, cnBalanceUnavailable, now)

	return &AccountQuotaSummary{
		ID:               a.ID,
		Name:             maskedName,
		Email:            maskedEmail,
		Platform:         a.Platform,
		Type:             a.Type,
		GroupIDs:         copiedGroups,
		Status:           a.Status,
		Schedulable:      a.Schedulable,
		Available:        available,
		RateLimitResetAt: rateLimitResetAt,
		ExpiresAt:        expiresAt,
		Quota:            quota,
		Spend:            spend,
	}
}

func resolveRawAccountEmail(a *service.Account) (email string, structured bool) {
	if a == nil {
		return "", false
	}
	if v := strings.TrimSpace(a.GetCredential("email")); v != "" {
		return v, true
	}
	if a.Extra != nil {
		if v, ok := a.Extra["email"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v), true
		}
	}
	if v := redact.ExtractFirstEmail(a.Name); v != "" {
		return v, false
	}
	return "", false
}

// computeAccountAvailable 直接复用 service.Account.IsSchedulableAt 调度判定，并叠加上游健康/余额信号。
func computeAccountAvailable(a *service.Account, usage *service.UsageInfo, cnBalanceUnavailable bool, now time.Time) bool {
	if a == nil || !a.IsSchedulableAt(now) {
		return false
	}
	if usage != nil && (usage.IsBanned || usage.IsForbidden || usage.NeedsReauth) {
		return false
	}
	if cnBalanceUnavailable {
		return false
	}
	return true
}

func resolveUsageObservedAt(usage *service.UsageInfo) *time.Time {
	if usage == nil {
		return nil
	}
	failedBillingFetchedAt := ""
	if b := usage.GrokBilling; b != nil {
		// 仅使用成功探测时间戳，避免把失败写回的 UpdatedAt/FetchedAt 当作旧余额的最新观测时间。
		if b.StatusCode == 0 || b.StatusCode < 400 {
			for _, candidate := range []string{b.FetchedAt, b.MonthlyUpdatedAt, b.WeeklyUpdatedAt} {
				if t := parseOptionalTime(candidate); t != nil {
					return t
				}
			}
		} else {
			failedBillingFetchedAt = strings.TrimSpace(b.FetchedAt)
		}
	}
	for _, candidate := range []string{usage.GrokLastQuotaProbeAt, usage.GrokLastHeadersSeenAt} {
		trimmed := strings.TrimSpace(candidate)
		if failedBillingFetchedAt != "" && trimmed == failedBillingFetchedAt {
			continue
		}
		if t := parseOptionalTime(trimmed); t != nil {
			return t
		}
	}
	return usage.UpdatedAt
}

func appendUsageWindows(windows *[]AccountQuotaWindow, usage *service.UsageInfo, now time.Time) {
	appendProgressWindow(windows, "5h", "", usage.FiveHour, now)
	appendProgressWindow(windows, "7d", "", usage.SevenDay, now)
	appendProgressWindow(windows, "7d", "sonnet", usage.SevenDaySonnet, now)
	appendProgressWindow(windows, "7d", "fable", usage.SevenDayFable, now)
	appendProgressWindow(windows, "30d", "", usage.ThirtyDay, now)

	// Grok 响应头本身不携带周期类型，标签固定为 "quota" 而非假定 "daily"。
	appendXAIQuotaWindow(windows, "quota", "requests", usage.GrokRequestQuota, now)
	appendXAIQuotaWindow(windows, "quota", "tokens", usage.GrokTokenQuota, now)

	if len(usage.AntigravityQuotaGroups) > 0 {
		for _, grp := range usage.AntigravityQuotaGroups {
			if grp == nil {
				continue
			}
			scope := sanitizeLabel(grp.Key, "")
			if scope == "" {
				scope = sanitizeLabel(grp.Name, "")
			}
			for _, w := range grp.Windows {
				if w == nil {
					continue
				}
				var resetAt *time.Time
				if w.ResetsAt != nil {
					t := w.ResetsAt.UTC()
					resetAt = &t
				}
				if item, ok := makePercentWindow(sanitizeWindowName(w.Window), scope, w.Utilization, resetAt, now); ok {
					*windows = append(*windows, item)
				}
			}
		}
	} else if len(usage.AntigravityQuota) > 0 {
		models := make([]string, 0, len(usage.AntigravityQuota))
		for model := range usage.AntigravityQuota {
			models = append(models, model)
		}
		sort.Strings(models)
		for _, model := range models {
			q := usage.AntigravityQuota[model]
			if q == nil {
				continue
			}
			if item, ok := makePercentWindow("total", sanitizeLabel(model, "model"), float64(q.Utilization), parseOptionalTime(q.ResetTime), now); ok {
				*windows = append(*windows, item)
			}
		}
	}
}

func appendProgressWindow(windows *[]AccountQuotaWindow, name, scope string, p *service.UsageProgress, now time.Time) {
	if p == nil || p.UtilizationUnknown {
		return
	}
	var resetAt *time.Time
	if p.ResetsAt != nil {
		t := p.ResetsAt.UTC()
		resetAt = &t
	}
	if item, ok := makePercentWindow(name, scope, p.Utilization, resetAt, now); ok {
		*windows = append(*windows, item)
	}
}

func appendXAIQuotaWindow(windows *[]AccountQuotaWindow, name, scope string, q *xai.QuotaWindow, now time.Time) {
	// 缺少 Remaining 时已用量未知，不假定已用 100%。
	if q == nil || q.Limit == nil || *q.Limit <= 0 || q.Remaining == nil {
		return
	}
	used := *q.Limit - *q.Remaining
	if used < 0 {
		used = 0
	}
	usedPct := float64(used) / float64(*q.Limit) * 100
	var resetAt *time.Time
	if q.ResetAt != "" {
		resetAt = parseOptionalTime(q.ResetAt)
	} else if q.ResetUnix != nil && *q.ResetUnix > 0 {
		t := time.Unix(*q.ResetUnix, 0).UTC()
		resetAt = &t
	}
	if item, ok := makePercentWindow(name, scope, usedPct, resetAt, now); ok {
		*windows = append(*windows, item)
	}
}

func appendUsageBalances(balances *[]AccountQuotaBalance, usage *service.UsageInfo) {
	for _, credit := range usage.AICredits {
		rem, ok := safeRoundFloat(credit.Amount, 4)
		if !ok {
			continue
		}
		*balances = append(*balances, AccountQuotaBalance{
			Scope:     sanitizeLabel(credit.CreditType, ""),
			Currency:  "CREDITS",
			Remaining: &rem,
		})
	}
	if b := usage.GrokBilling; b != nil {
		if b.PrepaidBalance != nil {
			if rem, ok := safeRoundFloat(*b.PrepaidBalance, 4); ok {
				*balances = append(*balances, AccountQuotaBalance{
					Scope:     "prepaid",
					Currency:  "USD",
					Remaining: &rem,
				})
			}
		}
		if b.MonthlyLimit != nil && isFinite(*b.MonthlyLimit) && *b.MonthlyLimit > 0 {
			resetAt := parseOptionalTime(b.BillingPeriodEnd)
			if b.MonthlyUsed != nil {
				if item, ok := makeQuotaBalance("monthly", "USD", *b.MonthlyLimit, *b.MonthlyUsed, resetAt); ok {
					*balances = append(*balances, item)
				}
			} else if limitVal, ok := safeRoundFloat(*b.MonthlyLimit, 4); ok {
				// MonthlyUsed 未知时只输出上限，不伪造已用 0%。
				*balances = append(*balances, AccountQuotaBalance{
					Scope:    "monthly",
					Currency: "USD",
					Limit:    &limitVal,
					ResetAt:  resetAt,
				})
			}
		}
	}
}

func appendLocalAccountQuotaBalances(balances *[]AccountQuotaBalance, a *service.Account) {
	if limit := a.GetQuotaLimit(); isFinite(limit) && limit > 0 {
		if item, ok := makeQuotaBalance("total", "USD", limit, a.GetQuotaUsed(), nil); ok {
			*balances = append(*balances, item)
		}
	}
	if limit := a.GetQuotaDailyLimit(); isFinite(limit) && limit > 0 {
		used := a.GetQuotaDailyUsed()
		if a.IsDailyQuotaPeriodExpired() {
			used = 0
		}
		var resetAt *time.Time
		if a.Extra != nil {
			if raw, ok := a.Extra["quota_daily_reset_at"].(string); ok {
				resetAt = parseOptionalTime(raw)
			}
		}
		if item, ok := makeQuotaBalance("daily", "USD", limit, used, resetAt); ok {
			*balances = append(*balances, item)
		}
	}
	if limit := a.GetQuotaWeeklyLimit(); isFinite(limit) && limit > 0 {
		used := a.GetQuotaWeeklyUsed()
		if a.IsWeeklyQuotaPeriodExpired() {
			used = 0
		}
		var resetAt *time.Time
		if a.Extra != nil {
			if raw, ok := a.Extra["quota_weekly_reset_at"].(string); ok {
				resetAt = parseOptionalTime(raw)
			}
		}
		if item, ok := makeQuotaBalance("weekly", "USD", limit, used, resetAt); ok {
			*balances = append(*balances, item)
		}
	}
}

func appendCNQuotaFromExtra(windows *[]AccountQuotaWindow, provider string, extra map[string]any, now time.Time, updateTimestamp func(*time.Time)) {
	if len(extra) == 0 {
		return
	}
	prevW := len(*windows)
	for _, spec := range []struct {
		name  string
		used  string
		reset string
	}{
		{name: "5h", used: provider + "_5h_used_percent", reset: provider + "_5h_reset_at"},
		{name: "weekly", used: provider + "_weekly_used_percent", reset: provider + "_weekly_reset_at"},
		{name: "monthly", used: provider + "_monthly_used_percent", reset: provider + "_monthly_reset_at"},
	} {
		usedPct, ok := parseAnyFloat(extra[spec.used])
		if !ok {
			continue
		}
		var resetAt *time.Time
		if raw, ok := extra[spec.reset].(string); ok {
			resetAt = parseOptionalTime(raw)
		}
		if item, ok := makePercentWindow(spec.name, "", usedPct, resetAt, now); ok {
			*windows = append(*windows, item)
		}
	}
	if len(*windows) > prevW {
		if raw, ok := extra[provider+"_usage_updated_at"].(string); ok {
			updateTimestamp(parseOptionalTime(raw))
		}
	}
}

func appendCNBalanceResult(balances *[]AccountQuotaBalance, res *service.CNProviderBalanceResult) {
	if len(res.Balances) > 0 {
		for _, entry := range res.Balances {
			rem, ok := safeRoundFloat(entry.Balance, 4)
			if !ok {
				continue
			}
			*balances = append(*balances, AccountQuotaBalance{
				Currency:  sanitizeCurrency(entry.Currency, "CNY"),
				Remaining: &rem,
			})
		}
		return
	}
	if rem, ok := safeRoundFloat(res.Balance, 4); ok {
		*balances = append(*balances, AccountQuotaBalance{
			Currency:  sanitizeCurrency(res.Currency, "CNY"),
			Remaining: &rem,
		})
	}
}

func appendCNBalanceFromExtra(balances *[]AccountQuotaBalance, provider string, extra map[string]any, updateTimestamp func(*time.Time)) (available bool, hasAvailable bool) {
	if len(extra) == 0 {
		return true, false
	}
	if avail, ok := extra[provider+"_balance_available"].(bool); ok {
		available = avail
		hasAvailable = true
	}

	prevB := len(*balances)
	if rawList, ok := extra[provider+"_balances"]; ok {
		entries := parseCNBalanceEntries(rawList)
		for _, entry := range entries {
			rem, ok := safeRoundFloat(entry.Balance, 4)
			if !ok {
				continue
			}
			*balances = append(*balances, AccountQuotaBalance{
				Currency:  sanitizeCurrency(entry.Currency, "CNY"),
				Remaining: &rem,
			})
		}
	}

	if len(*balances) == prevB {
		if bal, ok := parseAnyFloat(extra[provider+"_balance"]); ok {
			if rem, ok := safeRoundFloat(bal, 4); ok {
				currency, _ := extra[provider+"_balance_currency"].(string)
				*balances = append(*balances, AccountQuotaBalance{
					Currency:  sanitizeCurrency(currency, "CNY"),
					Remaining: &rem,
				})
			}
		}
	}

	if len(*balances) > prevB {
		if raw, ok := extra[provider+"_balance_updated_at"].(string); ok {
			updateTimestamp(parseOptionalTime(raw))
		}
	}
	return available, hasAvailable
}

func parseCNBalanceEntries(raw any) []service.CNProviderBalanceEntry {
	switch v := raw.(type) {
	case []service.CNProviderBalanceEntry:
		return v
	case []any:
		out := make([]service.CNProviderBalanceEntry, 0, len(v))
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			bal, ok := parseAnyFloat(m["balance"])
			if !ok {
				continue
			}
			currency, _ := m["currency"].(string)
			out = append(out, service.CNProviderBalanceEntry{Currency: currency, Balance: bal})
		}
		return out
	default:
		return nil
	}
}

func makePercentWindow(name, scope string, usedPercent float64, resetAt *time.Time, now time.Time) (AccountQuotaWindow, bool) {
	if !isFinite(usedPercent) {
		return AccountQuotaWindow{}, false
	}
	if resetAt != nil && !now.Before(*resetAt) {
		usedPercent = 0
	}
	if usedPercent < 0 {
		usedPercent = 0
	}
	used, ok := safeRoundFloat(usedPercent, 2)
	if !ok {
		return AccountQuotaWindow{}, false
	}
	remaining, ok := safeRoundFloat(100-usedPercent, 2)
	if !ok {
		remaining = 0
	}
	if remaining < 0 {
		remaining = 0
	}
	if remaining > 100 {
		remaining = 100
	}
	return AccountQuotaWindow{
		Name:             name,
		Scope:            scope,
		UsedPercent:      used,
		RemainingPercent: remaining,
		ResetAt:          resetAt,
	}, true
}

func makeQuotaBalance(scope, currency string, limit, used float64, resetAt *time.Time) (AccountQuotaBalance, bool) {
	if !isFinite(limit) || limit <= 0 || !isFinite(used) {
		return AccountQuotaBalance{}, false
	}
	if used < 0 {
		used = 0
	}
	remaining := limit - used
	if remaining < 0 {
		remaining = 0
	}
	limitVal, ok1 := safeRoundFloat(limit, 4)
	usedVal, ok2 := safeRoundFloat(used, 4)
	remVal, ok3 := safeRoundFloat(remaining, 4)
	if !ok1 || !ok2 || !ok3 {
		return AccountQuotaBalance{}, false
	}
	var pctVal *float64
	if p, ok := safeRoundFloat(used/limit*100, 2); ok {
		pctVal = &p
	}
	return AccountQuotaBalance{
		Scope:       scope,
		Currency:    sanitizeCurrency(currency, "USD"),
		Limit:       &limitVal,
		Used:        &usedVal,
		Remaining:   &remVal,
		UsedPercent: pctVal,
		ResetAt:     resetAt,
	}, true
}

func sanitizeCurrency(raw, fallback string) string {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	if upper == "" {
		if _, ok := allowedSummaryCurrencies[fallback]; ok {
			return fallback
		}
		return "UNKNOWN"
	}
	if _, ok := allowedSummaryCurrencies[upper]; ok {
		return upper
	}
	return "UNKNOWN"
}

func sanitizeWindowName(raw string) string {
	key := strings.ToLower(strings.TrimSpace(raw))
	if mapped, ok := allowedSummaryWindowNames[key]; ok {
		return mapped
	}
	return "window"
}

func sanitizeLabel(raw, fallback string) string {
	cleaned := redact.MaskAccountText(strings.TrimSpace(raw))
	cleaned = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, cleaned)
	runes := []rune(cleaned)
	if len(runes) > 64 {
		cleaned = string(runes[:64])
	}
	if cleaned == "" {
		return fallback
	}
	return cleaned
}

func parseOptionalTime(raw string) *time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, trimmed); err == nil {
			utc := t.UTC()
			return &utc
		}
	}
	return nil
}

func parseAnyFloat(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, isFinite(v)
	case float32:
		f := float64(v)
		return f, isFinite(f)
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil && isFinite(f)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil && isFinite(f)
	default:
		return 0, false
	}
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func safeRoundFloat(v float64, decimals int) (float64, bool) {
	if !isFinite(v) {
		return 0, false
	}
	factor := math.Pow10(decimals)
	scaled := v * factor
	if !isFinite(scaled) {
		return 0, false
	}
	rounded := math.Round(scaled) / factor
	if !isFinite(rounded) {
		return 0, false
	}
	return rounded, true
}
