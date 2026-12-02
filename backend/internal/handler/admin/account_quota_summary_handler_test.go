package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type quotaSummaryAdminServiceStub struct {
	service.AdminService
	accounts       []service.Account
	scopedAccounts []service.Account
	lastGroupID    int64
}

func (s *quotaSummaryAdminServiceStub) ListAccounts(_ context.Context, _, _ int, _, _, _, _ string, groupID int64, _, _, _ string) ([]service.Account, int64, error) {
	s.lastGroupID = groupID
	return s.accounts, int64(len(s.accounts)), nil
}

func (s *quotaSummaryAdminServiceStub) ScopedAdminListQuotaSummary(_ context.Context, _ pagination.PaginationParams, _, _, _ string, groupID int64) ([]service.Account, int64, error) {
	s.lastGroupID = groupID
	return s.scopedAccounts, int64(len(s.scopedAccounts)), nil
}

func (s *quotaSummaryAdminServiceStub) GetAccount(_ context.Context, id int64) (*service.Account, error) {
	for i := range s.accounts {
		if s.accounts[i].ID == id {
			a := s.accounts[i]
			return &a, nil
		}
	}
	for i := range s.scopedAccounts {
		if s.scopedAccounts[i].ID == id {
			a := s.scopedAccounts[i]
			return &a, nil
		}
	}
	return nil, errors.New("not found")
}

type quotaSummaryUsageRepoStub struct {
	service.UsageLogRepository
	statsByID map[int64]*usagestats.AccountStats
	lastStart time.Time
	batchErr  error
}

func (r *quotaSummaryUsageRepoStub) GetAccountWindowStatsBatch(_ context.Context, accountIDs []int64, startTime time.Time) (map[int64]*usagestats.AccountStats, error) {
	r.lastStart = startTime
	if r.batchErr != nil {
		return nil, r.batchErr
	}
	out := make(map[int64]*usagestats.AccountStats, len(accountIDs))
	for _, id := range accountIDs {
		if s, ok := r.statsByID[id]; ok {
			out[id] = s
		}
	}
	return out, nil
}

type quotaSummaryAccountRepoStub struct {
	service.AccountRepository
	byID         map[int64]*service.Account
	getByIDCalls int
}

func (r *quotaSummaryAccountRepoStub) GetByID(_ context.Context, id int64) (*service.Account, error) {
	r.getByIDCalls++
	if a, ok := r.byID[id]; ok {
		return a, nil
	}
	return nil, errors.New("not found")
}

type cnQuotaReaderStub struct {
	byID map[int64]*service.CNProviderQuotaProbeResult
	err  error
}

func (s *cnQuotaReaderStub) QueryUsage(_ context.Context, accountID int64) (*service.CNProviderQuotaProbeResult, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.byID[accountID], nil
}

type cnBalanceReaderStub struct {
	byID map[int64]*service.CNProviderBalanceResult
	err  error
}

func (s *cnBalanceReaderStub) QueryBalance(_ context.Context, accountID int64) (*service.CNProviderBalanceResult, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.byID[accountID], nil
}

func TestAccountHandler_GetQuotaSummary_AdminAndRedaction(t *testing.T) {
	gin.SetMode(gin.TestMode)

	notes := "私有号商备注 secret-vendor"
	acc1 := service.Account{
		ID:          1,
		Name:        "主力-alice.wang@gmail.com 13812345678",
		Notes:       &notes,
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		GroupIDs:    []int64{1, 2},
		Credentials: map[string]any{
			"email":         "alice.wang@gmail.com",
			"access_token":  "tok-secret-1",
			"refresh_token": "ref-secret-1",
		},
		Extra: map[string]any{
			"codex_5h_used_percent":  28.5,
			"codex_5h_reset_at":      time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339),
			"codex_7d_used_percent":  12.0,
			"codex_usage_updated_at": time.Now().UTC().Format(time.RFC3339),
		},
	}
	acc2 := service.Account{
		ID:          2,
		Name:        "DeepSeek-主号",
		Platform:    service.PlatformDeepseek,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		GroupIDs:    []int64{3},
		Credentials: map[string]any{"api_key": "sk-secret-deepseek-999999"},
		Extra: map[string]any{
			"deepseek_balance":            42.5,
			"deepseek_balance_currency":   "CNY",
			"deepseek_balance_available":  true,
			"deepseek_balance_updated_at": "2026-12-01T17:30:00Z",
		},
	}

	adminStub := &quotaSummaryAdminServiceStub{accounts: []service.Account{acc1, acc2}}
	usageRepo := &quotaSummaryUsageRepoStub{
		statsByID: map[int64]*usagestats.AccountStats{
			1: {Requests: 25, Tokens: 120000, Cost: 3.4567},
			2: {Requests: 10, Tokens: 50000, Cost: 0.25},
		},
	}
	accRepo := &quotaSummaryAccountRepoStub{byID: map[int64]*service.Account{1: &acc1, 2: &acc2}}
	usageSvc := service.NewAccountUsageService(accRepo, usageRepo, nil, nil, nil, nil, nil, nil, nil, nil)

	h := NewAccountHandler(adminStub, nil, nil, nil, nil, nil, usageSvc, nil, nil, nil, nil, nil, nil)

	r := gin.New()
	r.GET("/api/v1/admin/accounts/quota-summary", h.GetQuotaSummary)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/quota-summary?spend_window=7d", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	body := w.Body.String()
	for _, secret := range []string{"alice.wang@gmail.com", "13812345678", "tok-secret-1", "ref-secret-1", "secret-vendor", "sk-secret-deepseek-999999"} {
		require.NotContains(t, body, secret)
	}

	var resp struct {
		Code int `json:"code"`
		Data struct {
			Items []struct {
				ID       int64  `json:"id"`
				Name     string `json:"name"`
				Email    string `json:"email"`
				Platform string `json:"platform"`
				Quota    struct {
					Windows []struct {
						Name             string  `json:"name"`
						UsedPercent      float64 `json:"used_percent"`
						RemainingPercent float64 `json:"remaining_percent"`
					} `json:"windows"`
					Balances []struct {
						Currency  string   `json:"currency"`
						Remaining *float64 `json:"remaining"`
					} `json:"balances"`
				} `json:"quota"`
				Spend struct {
					Window   string  `json:"window"`
					Requests int64   `json:"requests"`
					Tokens   int64   `json:"tokens"`
					CostUSD  float64 `json:"cost_usd"`
				} `json:"spend"`
			} `json:"items"`
			Total int64 `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, int64(2), resp.Data.Total)
	require.Len(t, resp.Data.Items, 2)

	item1 := resp.Data.Items[0]
	require.Equal(t, "主力-al***ng@gmail.com 138****5678", item1.Name)
	require.Equal(t, "al***ng@gmail.com", item1.Email)
	require.Equal(t, "7d", item1.Spend.Window)
	require.Equal(t, int64(25), item1.Spend.Requests)
	require.Equal(t, 3.4567, item1.Spend.CostUSD)
	require.Len(t, item1.Quota.Windows, 2)
	require.Equal(t, 71.5, item1.Quota.Windows[0].RemainingPercent)

	item2 := resp.Data.Items[1]
	require.Len(t, item2.Quota.Balances, 1)
	require.Equal(t, "CNY", item2.Quota.Balances[0].Currency)
	require.NotNil(t, item2.Quota.Balances[0].Remaining)
	require.Equal(t, 42.5, *item2.Quota.Balances[0].Remaining)

	// 非法 spend_window 应返回 400
	wBad := httptest.NewRecorder()
	r.ServeHTTP(wBad, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/quota-summary?spend_window=99d", nil))
	require.Equal(t, http.StatusBadRequest, wBad.Code)
}

func TestAccountHandler_GetQuotaSummary_LiveCNProviders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	zhipu := service.Account{
		ID:          10,
		Name:        "智谱Coding",
		Platform:    service.PlatformZhipu,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Credentials: map[string]any{"account_mode": "coding"},
	}
	deepseek := service.Account{
		ID:          11,
		Name:        "DeepSeekPayG",
		Platform:    service.PlatformDeepseek,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
	}

	adminStub := &quotaSummaryAdminServiceStub{accounts: []service.Account{zhipu, deepseek}}
	h := NewAccountHandler(adminStub, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h.SetCNProviderServices(
		&cnQuotaReaderStub{byID: map[int64]*service.CNProviderQuotaProbeResult{
			10: {
				Provider:  service.PlatformZhipu,
				Success:   true,
				FetchedAt: 1796140800,
				Tiers: []service.CNQuotaTier{
					{Window: "5h", UsedPercent: 60.0, ResetAt: time.Now().UTC().Add(3 * time.Hour).Format(time.RFC3339)},
				},
			},
		}},
		&cnBalanceReaderStub{byID: map[int64]*service.CNProviderBalanceResult{
			11: {
				Provider:  service.PlatformDeepseek,
				Success:   true,
				Available: true,
				FetchedAt: 1796140800,
				Balances: []service.CNProviderBalanceEntry{
					{Currency: "CNY", Balance: 88.88},
					{Currency: "USD", Balance: 12.34},
				},
			},
		}},
	)

	r := gin.New()
	r.GET("/api/v1/admin/accounts/quota-summary", h.GetQuotaSummary)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/quota-summary?live_usage=true", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"used_percent":60`)
	require.Contains(t, w.Body.String(), `"remaining_percent":40`)
	require.Contains(t, w.Body.String(), `"remaining":88.88`)
	require.Contains(t, w.Body.String(), `"remaining":12.34`)
}

func TestAccountHandler_GetQuotaSummary_ScopedAdminKeyIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)

	allowedAcc := service.Account{
		ID:          101,
		Name:        "alice@example.com",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		GroupIDs:    []int64{1, 99}, // 分组 99 未授权，不应暴露
		Credentials: map[string]any{"email": "alice@example.com"},
	}
	deniedAcc := service.Account{
		ID:          102,
		Name:        "bob@example.com",
		Platform:    service.PlatformAnthropic,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		GroupIDs:    []int64{2},
		Credentials: map[string]any{"email": "bob@example.com"},
	}

	adminStub := &quotaSummaryAdminServiceStub{
		scopedAccounts: []service.Account{allowedAcc, deniedAcc},
	}
	usageRepo := &quotaSummaryUsageRepoStub{
		statsByID: map[int64]*usagestats.AccountStats{
			101: {Requests: 5, Tokens: 1000, Cost: 0.12},
		},
	}
	accRepo := &quotaSummaryAccountRepoStub{byID: map[int64]*service.Account{101: &allowedAcc, 102: &deniedAcc}}
	usageSvc := service.NewAccountUsageService(accRepo, usageRepo, nil, nil, nil, nil, nil, nil, nil, nil)
	h := NewAccountHandler(adminStub, nil, nil, nil, nil, nil, usageSvc, nil, nil, nil, nil, nil, nil)

	t.Run("only accounts.quota_summary.read succeeds with filtered accounts and groups", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			p := &adminaccess.Principal{
				Policy: adminaccess.Policy{
					Rules: []adminaccess.Rule{{
						Permissions:  []string{"accounts.quota_summary.read"},
						GroupIDs:     []int64{1},
						AccountTypes: []string{"oauth"},
						Platforms:    []string{"openai"},
					}},
				},
			}
			c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), p))
		})
		r.Use(h.ScopedAdminKeyAccounts)
		r.GET("/api/v1/admin/accounts/quota-summary", h.GetQuotaSummary)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/quota-summary", nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		body := w.Body.String()
		require.Contains(t, body, `"al***ce@example.com"`)
		require.NotContains(t, body, "alice@example.com")
		require.NotContains(t, body, "bob@example.com")
		require.NotContains(t, body, "99")
		require.True(t, strings.Contains(body, `"group_ids":[1]`))
		// 非实时查询不应逐账号 GetByID 加载完整凭证与代理配置
		require.Equal(t, 0, accRepo.getByIDCalls)
	})

	t.Run("spend query failure returns error instead of fabricated zeros", func(t *testing.T) {
		usageRepo.batchErr = errors.New("db unavailable")
		defer func() { usageRepo.batchErr = nil }()

		r := gin.New()
		r.Use(func(c *gin.Context) {
			p := &adminaccess.Principal{
				Policy: adminaccess.Policy{
					Rules: []adminaccess.Rule{{
						Permissions:  []string{"accounts.quota_summary.read"},
						GroupIDs:     []int64{1},
						AccountTypes: []string{"oauth"},
						Platforms:    []string{"openai"},
					}},
				},
			}
			c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), p))
		})
		r.Use(h.ScopedAdminKeyAccounts)
		r.GET("/api/v1/admin/accounts/quota-summary", h.GetQuotaSummary)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/quota-summary", nil))
		require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	})

	t.Run("accounts.read without accounts.quota_summary.read is rejected with 403", func(t *testing.T) {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			p := &adminaccess.Principal{
				Policy: adminaccess.Policy{
					Rules: []adminaccess.Rule{{
						Permissions:  []string{"accounts.read"},
						GroupIDs:     []int64{1},
						AccountTypes: []string{"oauth"},
					}},
				},
			}
			c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), p))
		})
		r.Use(h.ScopedAdminKeyAccounts)
		r.GET("/api/v1/admin/accounts/quota-summary", h.GetQuotaSummary)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/quota-summary", nil))
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	})
}

func TestMergeLiveUsageWithBaseline(t *testing.T) {
	prevValid := &service.UsageInfo{
		FiveHour: &service.UsageProgress{Utilization: 40},
	}
	degradedTimeout := &service.UsageInfo{
		Error:     "upstream timeout",
		ErrorCode: "network_error",
	}
	degraded401 := &service.UsageInfo{
		Error:       "token expired",
		ErrorCode:   "unauthenticated",
		NeedsReauth: true,
	}
	liveValid := &service.UsageInfo{
		FiveHour: &service.UsageProgress{Utilization: 55},
	}

	gotTimeout := mergeLiveUsageWithBaseline(prevValid, degradedTimeout)
	require.NotNil(t, gotTimeout.FiveHour)
	require.Equal(t, float64(40), gotTimeout.FiveHour.Utilization, "超时降级应保留先前成功额度")
	require.False(t, gotTimeout.NeedsReauth)

	got401 := mergeLiveUsageWithBaseline(prevValid, degraded401)
	require.NotNil(t, got401.FiveHour)
	require.Equal(t, float64(40), got401.FiveHour.Utilization, "401 降级应保留先前额度同时叠加重认证标记")
	require.True(t, got401.NeedsReauth, "不能掩盖最新 401 重认证失效信号")

	gotLive := mergeLiveUsageWithBaseline(prevValid, liveValid)
	require.Equal(t, float64(55), gotLive.FiveHour.Utilization)

	gotNoPrev := mergeLiveUsageWithBaseline(nil, degraded401)
	require.True(t, gotNoPrev.NeedsReauth)
}
