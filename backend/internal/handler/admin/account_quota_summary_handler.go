package admin

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"golang.org/x/sync/errgroup"
)

const quotaSummaryPermission = "accounts.quota_summary.read"

// GetQuotaSummary 返回脱敏后的账号状态、额度百分比/余额与本地花费汇总。
// GET /api/v1/admin/accounts/quota-summary
func (h *AccountHandler) GetQuotaSummary(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}

	platform := strings.TrimSpace(c.Query("platform"))
	accountType := strings.TrimSpace(c.Query("type"))
	status := strings.TrimSpace(c.Query("status"))

	groupID, ok := parseQuotaSummaryGroupFilter(c)
	if !ok {
		return
	}

	spendWindow, spendStart, ok := parseQuotaSummarySpendWindow(c.DefaultQuery("spend_window", "today"))
	if !ok {
		response.BadRequest(c, "spend_window 仅支持 today、7d 或 30d")
		return
	}

	liveUsage := parseBoolQueryWithDefault(c.Query("live_usage"), false)

	ctx := c.Request.Context()
	principal := adminaccess.RestrictedFromContext(ctx)

	var (
		accounts []service.Account
		total    int64
		err      error
	)

	if principal != nil {
		scopedAPI, ok := h.adminService.(service.ScopedAdminQuotaSummaryAccounts)
		if !ok {
			response.Error(c, 503, "受限账户额度汇总服务不可用")
			return
		}
		accounts, total, err = scopedAPI.ScopedAdminListQuotaSummary(
			ctx,
			pagination.PaginationParams{Page: page, PageSize: pageSize},
			platform,
			accountType,
			status,
			groupID,
		)
		if err != nil {
			response.Error(c, 503, "账户额度汇总查询失败")
			return
		}
		filtered := make([]service.Account, 0, len(accounts))
		for i := range accounts {
			a := &accounts[i]
			if principal.Policy.AllowsAccount(quotaSummaryPermission, scopedAccountResource(a)) {
				filtered = append(filtered, *a)
			}
		}
		accounts = filtered
	} else {
		accounts, total, err = h.adminService.ListAccounts(
			ctx, page, pageSize, platform, accountType, status, "", groupID, "", "id", "asc",
		)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
	}

	if len(accounts) == 0 {
		response.Paginated(c, []*dto.AccountQuotaSummary{}, total, page, pageSize)
		return
	}

	opCtx := ctx
	if principal != nil {
		opCtx = service.WithScopedAdminAccountOperation(ctx, quotaSummaryPermission)
	}

	// 1. 批量拉取本地花费统计（today / 7d / 30d）；查询失败时显式报错，绝不静默伪造 0 花费。
	var spendByAccount map[int64]*service.WindowStats
	if h.accountUsageService != nil {
		stats, statsErr := h.accountUsageService.GetWindowStatsBatchForAccounts(opCtx, accounts, spendStart)
		if statsErr != nil {
			if principal != nil {
				response.Error(c, 503, "账户花费统计查询失败")
			} else {
				response.ErrorFrom(c, statsErr)
			}
			return
		}
		spendByAccount = stats
	}

	// 2. 先从本地缓存与被动快照建立基线；live_usage=true 时仅用有效实时结果覆盖，失败则保留先前成功快照。
	now := time.Now().UTC()
	usageByAccount := make(map[int64]*service.UsageInfo, len(accounts))
	if h.accountUsageService != nil {
		for i := range accounts {
			a := &accounts[i]
			if cached := h.accountUsageService.BuildCachedOrPassiveUsage(a, now); cached != nil {
				usageByAccount[a.ID] = cached
			}
		}
	}

	cnQuotaByAccount := make(map[int64]*service.CNProviderQuotaProbeResult)
	cnBalanceByAccount := make(map[int64]*service.CNProviderBalanceResult)

	if liveUsage {
		h.collectLiveQuotaSummary(opCtx, principal, accounts, usageByAccount, cnQuotaByAccount, cnBalanceByAccount)
	}

	// 3. 白名单投影输出
	items := make([]*dto.AccountQuotaSummary, 0, len(accounts))
	for i := range accounts {
		a := &accounts[i]
		visibleGroups := a.GroupIDs
		if principal != nil {
			visibleGroups = filterAllowedGroupIDs(a, principal.Policy, quotaSummaryPermission)
		}
		items = append(items, dto.AccountQuotaSummaryFromService(dto.AccountQuotaSummaryInput{
			Account:     a,
			GroupIDs:    visibleGroups,
			Usage:       usageByAccount[a.ID],
			CNQuota:     cnQuotaByAccount[a.ID],
			CNBalance:   cnBalanceByAccount[a.ID],
			Spend:       spendByAccount[a.ID],
			SpendWindow: spendWindow,
			Now:         now,
		}))
	}

	response.Paginated(c, items, total, page, pageSize)
}

func (h *AccountHandler) collectLiveQuotaSummary(
	ctx context.Context,
	principal *adminaccess.Principal,
	accounts []service.Account,
	usageByAccount map[int64]*service.UsageInfo,
	cnQuotaByAccount map[int64]*service.CNProviderQuotaProbeResult,
	cnBalanceByAccount map[int64]*service.CNProviderBalanceResult,
) {
	liveUsageAccounts := make([]*service.Account, 0, len(accounts))
	cnQuotaIDs := make([]int64, 0)
	cnBalanceIDs := make([]int64, 0)

	for i := range accounts {
		a := &accounts[i]
		switch {
		case domain.IsCNProviderPlatform(a.Platform):
			if a.IsCodingPlan() {
				cnQuotaIDs = append(cnQuotaIDs, a.ID)
			} else if a.Platform == domain.PlatformDeepseek {
				cnBalanceIDs = append(cnBalanceIDs, a.ID)
			}
		case supportsLiveUsageProbe(a):
			// 受限管理密钥场景下，影子账号实时探测需同时具备母号权限；
			// 若母号未授权则跳过实时探测并保留基线被动快照，避免中断同页其他账号。
			if principal != nil && a.IsShadow() && !h.canAccessShadowParent(ctx, principal, a, quotaSummaryPermission) {
				continue
			}
			liveUsageAccounts = append(liveUsageAccounts, a)
		}
	}

	var mu sync.Mutex
	var wg sync.WaitGroup

	// 逐账号受控并发探测（并发上限 6）：
	// - Anthropic OAuth 走主动 GetUsage（覆盖原 GetUsageBatch 只走被动路径的缺口），SetupToken 保持被动；
	// - 单账号失败或失权仅降级保留基线快照，绝不连坐同页其他账号。
	if len(liveUsageAccounts) > 0 && h.accountUsageService != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(6)
			for _, acc := range liveUsageAccounts {
				account := acc
				g.Go(func() error {
					u, err := h.accountUsageService.GetUsage(gctx, account.ID, true)
					if err != nil || u == nil {
						return nil
					}
					mu.Lock()
					prev := usageByAccount[account.ID]
					usageByAccount[account.ID] = mergeLiveUsageWithBaseline(prev, u)
					mu.Unlock()
					// 管理员模式下，若账号探测前处于异常/限流状态且实时探测无报错，
					// 同步最新账号行，避免已自动恢复的账号在同一次响应中仍报旧 status/available。
					if principal == nil && account.Status != service.StatusActive && u.Error == "" && !u.IsForbidden && !u.IsBanned && !u.NeedsReauth && h.adminService != nil {
						if refreshed, rErr := h.adminService.GetAccount(gctx, account.ID); rErr == nil && refreshed != nil {
							mu.Lock()
							account.Status = refreshed.Status
							account.Schedulable = refreshed.Schedulable
							account.RateLimitResetAt = refreshed.RateLimitResetAt
							account.OverloadUntil = refreshed.OverloadUntil
							account.TempUnschedulableUntil = refreshed.TempUnschedulableUntil
							mu.Unlock()
						}
					}
					return nil
				})
			}
			_ = g.Wait()
		}()
	}

	if len(cnQuotaIDs) > 0 && h.cnProviderQuota != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(6)
			for _, id := range cnQuotaIDs {
				accountID := id
				g.Go(func() error {
					res, err := h.cnProviderQuota.QueryUsage(gctx, accountID)
					if err == nil && res != nil && res.Success {
						mu.Lock()
						cnQuotaByAccount[accountID] = res
						mu.Unlock()
					}
					return nil
				})
			}
			_ = g.Wait()
		}()
	}

	if len(cnBalanceIDs) > 0 && h.cnProviderBalance != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(6)
			for _, id := range cnBalanceIDs {
				accountID := id
				g.Go(func() error {
					res, err := h.cnProviderBalance.QueryBalance(gctx, accountID)
					if err == nil && res != nil && res.Success {
						mu.Lock()
						cnBalanceByAccount[accountID] = res
						mu.Unlock()
					}
					return nil
				})
			}
			_ = g.Wait()
		}()
	}

	wg.Wait()
}

// mergeLiveUsageWithBaseline 合并实时探测结果与基线快照：
//   - 若实时结果无报错或含有效额度数据，优先采用实时结果；
//   - 若实时结果失败且无有效额度（如 Antigravity 401/503 降级），保留先前有效额度与时间，
//     同时叠加最新的封禁/禁止/需重认证信号，避免掩盖账号失效状态。
func mergeLiveUsageWithBaseline(prev, live *service.UsageInfo) *service.UsageInfo {
	if live == nil {
		return prev
	}
	if (live.Error == "" && !live.IsForbidden && !live.IsBanned && !live.NeedsReauth) || usageHasQuotaData(live) {
		return live
	}
	if prev == nil || !usageHasQuotaData(prev) {
		return live
	}
	merged := *prev
	if live.NeedsReauth {
		merged.NeedsReauth = true
	}
	if live.IsForbidden {
		merged.IsForbidden = true
	}
	if live.IsBanned {
		merged.IsBanned = true
	}
	return &merged
}

func usageHasQuotaData(u *service.UsageInfo) bool {
	if u == nil {
		return false
	}
	return u.FiveHour != nil ||
		u.SevenDay != nil ||
		u.SevenDaySonnet != nil ||
		u.SevenDayFable != nil ||
		u.ThirtyDay != nil ||
		len(u.AntigravityQuotaGroups) > 0 ||
		len(u.AntigravityQuota) > 0 ||
		len(u.AICredits) > 0 ||
		u.GrokRequestQuota != nil ||
		u.GrokTokenQuota != nil ||
		u.GrokBilling != nil
}

func (h *AccountHandler) canAccessShadowParent(ctx context.Context, principal *adminaccess.Principal, a *service.Account, action string) bool {
	if principal == nil || a == nil || !a.IsShadow() {
		return true
	}
	if a.ParentAccountID == nil || *a.ParentAccountID == a.ID || h.adminService == nil {
		return false
	}
	parent, err := h.adminService.GetAccount(ctx, *a.ParentAccountID)
	if err != nil || parent == nil || parent.IsShadow() {
		return false
	}
	return principal.Policy.AllowsAccount(action, scopedAccountResource(parent))
}

func filterAllowedGroupIDs(a *service.Account, policy adminaccess.Policy, action string) []int64 {
	resource := scopedAccountResource(a)
	allowed := make([]int64, 0, len(a.GroupIDs))
	for _, g := range a.GroupIDs {
		if policy.AllowsGroup(action, resource, g) {
			allowed = append(allowed, g)
		}
	}
	return allowed
}

func supportsLiveUsageProbe(a *service.Account) bool {
	if a == nil {
		return false
	}
	switch a.Platform {
	case service.PlatformOpenAI:
		return a.Type == service.AccountTypeOAuth
	case service.PlatformAntigravity, service.PlatformGrok:
		return true
	case service.PlatformAnthropic:
		// 仅 OAuth 支持主动拉取 /api/oauth/usage；SetupToken 缺少 profile scope，保持被动快照。
		return a.Type == service.AccountTypeOAuth
	default:
		return false
	}
}

func parseQuotaSummaryGroupFilter(c *gin.Context) (int64, bool) {
	raw := strings.TrimSpace(c.Query("group"))
	if raw == "" {
		return 0, true
	}
	if raw == accountListGroupUngroupedQueryValue {
		return service.AccountListGroupUngrouped, true
	}
	groupID, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || groupID < -1 {
		response.BadRequest(c, "分组筛选无效")
		return 0, false
	}
	return groupID, true
}

func parseQuotaSummarySpendWindow(raw string) (string, time.Time, bool) {
	window := strings.ToLower(strings.TrimSpace(raw))
	today := timezone.Today()
	switch window {
	case "", "today":
		return "today", today, true
	case "7d":
		return "7d", today.AddDate(0, 0, -6), true
	case "30d":
		return "30d", today.AddDate(0, 0, -29), true
	default:
		return "", time.Time{}, false
	}
}
