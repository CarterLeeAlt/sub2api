//go:build unit

package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type permissionsProxyService struct {
	service.AdminService
	proxy *service.Proxy
}

func (s *permissionsProxyService) GetProxy(context.Context, int64) (*service.Proxy, error) {
	return s.proxy, nil
}

func TestScopedAdminPermissionsRefreshRejectsUnavailableProxyBeforeNetwork(t *testing.T) {
	gin.SetMode(gin.TestMode)
	expired := time.Now().Add(-time.Hour)
	for _, proxy := range []*service.Proxy{nil, {Status: "inactive"}, {Status: "active", ExpiresAt: &expired}} {
		h := &OpenAIOAuthHandler{adminService: &permissionsProxyService{proxy: proxy}}
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{Policy: adminaccess.Policy{GlobalPermissions: []string{"openai.tokens.refresh"}}}))
		})
		r.POST("/api/v1/admin/openai/refresh-token", h.RefreshToken)
		req := httptest.NewRequest("POST", "/api/v1/admin/openai/refresh-token", strings.NewReader(`{"refresh_token":"TEST_SECRET","proxy_id":14}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, 400, w.Code)
		require.NotContains(t, w.Body.String(), "SECRET")
	}
}

type scopedPermissionAccountService struct {
	scopedBulkAccountService
	listGroupID int64
}

func (s *scopedPermissionAccountService) ScopedAdminList(_ context.Context, _ pagination.PaginationParams, _, _, _, _ string, groupID int64) ([]service.Account, int64, error) {
	s.listGroupID = groupID
	return []service.Account{{ID: 1, Platform: "openai", Type: "oauth", GroupIDs: []int64{2}}}, 1, nil
}

func TestScopedAdminPermissionPaginationContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, query string
		groupID     int64
		invalid     bool
	}{
		{"无筛选", "page=1&page_size=100", 0, false},
		{"空分组", "group=", 0, false},
		{"补号前全局查重", "platform=openai&type=oauth&status=&group=&lite=1&include_scheduler_score=0&sort_by=id&sort_order=asc&page=1&page_size=100&timezone=Asia%2FShanghai", 0, false},
		{"监控分组", "platform=openai&type=oauth&status=&group=2&lite=1&include_scheduler_score=0&sort_by=id&sort_order=asc&page=1&page_size=100&timezone=Asia%2FShanghai", 2, false},
		{"查询限流账户", "platform=openai&type=oauth&status=rate_limited&group=2&lite=1&include_scheduler_score=0&sort_by=id&sort_order=asc&page=1&page_size=100&timezone=Asia%2FShanghai", 2, false},
		{"未分组", "group=-1", -1, false},
		{"非法负数", "group=-2", 0, true},
		{"非法文本", "group=invalid", 0, true},
		{"空白字符", "group=%20", 0, true},
		{"溢出数值", "group=9999999999999999999999", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			svc := &scopedPermissionAccountService{listGroupID: -99}
			h := &AccountHandler{adminService: svc}
			r.Use(func(c *gin.Context) {
				c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{Policy: adminaccess.Policy{Rules: []adminaccess.Rule{{Permissions: []string{"accounts.read"}, GroupIDs: []int64{2}, AccountTypes: []string{"oauth"}}}}}))
			})
			r.Use(h.ScopedAdminKeyAccounts)
			r.GET("/api/v1/admin/accounts", func(c *gin.Context) { t.Fatal("不应调用全权处理器") })
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/admin/accounts?"+tc.query, nil))
			if tc.invalid {
				require.Equal(t, 400, w.Code, w.Body.String())
				require.Equal(t, int64(-99), svc.listGroupID, "无效筛选不能触达账户查询")
				return
			}
			require.Equal(t, 200, w.Code, "账户查询失败（HTTP %d）：%s", w.Code, w.Body.String())
			require.Equal(t, tc.groupID, svc.listGroupID)
			var body struct {
				Data map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.Equal(t, float64(1), body.Data["pages"], "标准分页必须包含 pages")
			require.Equal(t, float64(1), body.Data["page"])
		})
	}
}

func (s *scopedPermissionAccountService) GetAccount(context.Context, int64) (*service.Account, error) {
	return &service.Account{ID: 1, Platform: "openai", Type: "oauth", GroupIDs: []int64{2, 3}, Credentials: map[string]any{
		"email": "test@example.com", "plan_type": "team", "access_token": "SECRET",
		"subscription_expires_source": service.OpenAISubscriptionSourceSubscriptions, "subscription_will_renew": false,
		"subscription_checked_at": "2026-10-24T00:00:00Z", "subscription_check_status": service.OpenAISubscriptionCheckStatusOK,
		"workspace_role": "account-member", "workspace_structure": "workspace", "subscription_fail_count": 2,
	}, Extra: map[string]any{"email": "test@example.com", "codex_usage_updated_at": "2026-10-24T00:00:00Z", "codex_7d_used_percent": 100, "codex_7d_reset_at": "2026-10-30T00:00:00Z", "private": "SECRET"}}, nil
}

func TestScopedAdminPermissionIdentityAndUsageAreIndependent(t *testing.T) {
	for _, permissions := range [][]string{{"accounts.read"}, {"accounts.read", "accounts.identity.read"}, {"accounts.read", "accounts.usage.read"}, {"accounts.read", "accounts.identity.read", "accounts.usage.read"}} {
		r := gin.New()
		policy := adminaccess.Policy{Rules: []adminaccess.Rule{{Permissions: permissions, GroupIDs: []int64{2}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}}}}
		h := &AccountHandler{adminService: &scopedPermissionAccountService{}}
		r.Use(func(c *gin.Context) {
			c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{Policy: policy}))
		})
		r.Use(h.ScopedAdminKeyAccounts)
		r.GET("/api/v1/admin/accounts/:id", func(c *gin.Context) { t.Fatal("不能调用全权读取") })
		r.GET("/api/v1/admin/accounts/:id/usage", func(c *gin.Context) { t.Fatal("不能绕过额度授权") })
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/admin/accounts/1", nil))
		require.Equal(t, 200, w.Code)
		require.NotContains(t, w.Body.String(), "SECRET")
		require.Contains(t, w.Body.String(), `"group_ids":[2]`)
		a := adminaccess.Account{ID: 1, GroupIDs: []int64{2}, Type: "oauth", Platform: "openai"}
		identityAllowed := policy.AllowsAccount("accounts.identity.read", a)
		for _, value := range []string{"test@example.com", `"subscription_expires_source":"subscriptions_active_until"`, `"subscription_will_renew":false`, `"subscription_checked_at":"2026-10-24T00:00:00Z"`, `"subscription_check_status":"ok"`, `"workspace_role":"account-member"`, `"workspace_structure":"workspace"`} {
			require.Equal(t, identityAllowed, strings.Contains(w.Body.String(), value), value)
		}
		require.NotContains(t, w.Body.String(), "subscription_fail_count")
		require.Equal(t, policy.AllowsAccount("accounts.usage.read", a), strings.Contains(w.Body.String(), "codex_7d_used_percent"))
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/admin/accounts/1/usage?source=active&force=true", nil))
		want := 404
		if policy.AllowsAccount("accounts.usage.read", a) {
			want = 503
		} // 已授权才会触达尚未接线的额度服务。
		require.Equal(t, want, w.Code)
		policy.Rules[0].GroupIDs = []int64{99}
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/admin/accounts/1/usage", nil))
		require.Equal(t, 404, w.Code)
	}
}

type scopedBasicGroupService struct{ service.AdminService }

func (*scopedBasicGroupService) GetGroup(context.Context, int64) (*service.Group, error) {
	return &service.Group{ID: 1, Name: "基本组", Platform: "openai", Status: "active"}, nil
}
func TestScopedAdminBasicGroupReadDoesNotReturnModels(t *testing.T) {
	policy := adminaccess.Policy{Rules: []adminaccess.Rule{{Permissions: []string{"groups.list.read"}, GroupIDs: []int64{1}, Platforms: []string{"openai"}}}}
	h := &GroupHandler{adminService: &scopedBasicGroupService{}}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{Policy: policy}))
	})
	r.Use(h.ScopedAdminKeyGroupModels)
	r.GET("/api/v1/admin/groups/:id", func(c *gin.Context) { t.Fatal("不能调用完整处理器") })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/admin/groups/1", nil))
	require.Equal(t, 200, w.Code, w.Body.String())
	require.JSONEq(t, `{"code":0,"message":"success","data":{"id":1,"name":"基本组","platform":"openai","status":"active"}}`, w.Body.String())
}

func TestScopedAdminPermissionRefreshRejectsMissingGlobalGrant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, policy := range []adminaccess.Policy{{}, {Rules: []adminaccess.Rule{{Permissions: []string{"accounts.refresh"}, AllGroups: true, AccountTypes: []string{"oauth"}}}}} {
		h := &OpenAIOAuthHandler{}
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{Policy: policy}))
		})
		r.POST("/api/v1/admin/openai/refresh-token", h.RefreshToken)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/admin/openai/refresh-token", strings.NewReader(`{"refresh_token":"SECRET"}`)))
		require.Equal(t, 403, w.Code)
		require.NotContains(t, w.Body.String(), "SECRET")
	}
}

type scopedPermissionRefreshAccount struct {
	service.AdminService
	service.AccountRepository
	account *service.Account
}

func (s *scopedPermissionRefreshAccount) GetAccount(context.Context, int64) (*service.Account, error) {
	return s.account, nil
}

func (s *scopedPermissionRefreshAccount) GetByID(context.Context, int64) (*service.Account, error) {
	return s.account, nil
}

func (s *scopedPermissionRefreshAccount) ScopedAdminList(context.Context, pagination.PaginationParams, string, string, string, string, int64) ([]service.Account, int64, error) {
	panic("unexpected account listing")
}

func (s *scopedPermissionRefreshAccount) ScopedAdminWrite(ctx context.Context, _ int64, _ string, _ map[string]json.RawMessage, run func(context.Context, *service.Account) (*service.Account, error)) (*service.Account, error) {
	return run(ctx, s.account)
}

func (s *scopedPermissionRefreshAccount) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, _ int64, _ map[string]any, _ *int64, credentials map[string]any) (bool, error) {
	s.account.Credentials = credentials
	return true, nil
}

func (*scopedPermissionRefreshAccount) EnsureOpenAIPrivacy(context.Context, *service.Account) string {
	return service.PrivacyModeTrainingOff
}

func TestScopedAdminPermissionAccountRefreshForcesSubscriptionCheck(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now().UTC()
	oldExpiry := now.Add(24 * time.Hour).Format(time.RFC3339)
	newExpiry := now.Add(48 * time.Hour).Format(time.RFC3339)
	var requests []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/accounts/check/v4-2023-04-27":
			_, _ = w.Write([]byte(`{"accounts":{"target":{"account":{"plan_type":"plus"}}}}`))
		case "/backend-api/subscriptions":
			_ = json.NewEncoder(w).Encode(map[string]string{"active_until": newExpiry})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	repo := &scopedPermissionRefreshAccount{account: &service.Account{
		ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, GroupIDs: []int64{2},
		Credentials: map[string]any{
			"access_token": "local-test-token", "chatgpt_account_id": "target", "plan_type": "plus",
			"subscription_expires_at": oldExpiry, "subscription_next_check_at": now.Add(time.Hour).Format(time.RFC3339),
		},
		Extra: map[string]any{"privacy_mode": service.PrivacyModeTrainingOff},
	}}
	oauth := service.NewOpenAIOAuthService(nil, nil)
	oauth.SetRefreshAPI(service.NewOAuthRefreshAPI(repo, nil))
	oauth.SetPrivacyClientFactory(func(string) (*req.Client, error) {
		return req.C().WrapRoundTripFunc(func(rt req.RoundTripper) req.RoundTripFunc {
			return func(r *req.Request) (*req.Response, error) {
				r.URL.Scheme, r.URL.Host = upstreamURL.Scheme, upstreamURL.Host
				return rt.RoundTrip(r)
			}
		}), nil
	})
	h := &AccountHandler{adminService: repo, openaiOAuthService: oauth}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		policy := adminaccess.Policy{Rules: []adminaccess.Rule{{Permissions: []string{"accounts.refresh"}, GroupIDs: []int64{2}, AccountTypes: []string{"oauth"}}}}
		c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{Policy: policy}))
	}, h.ScopedAdminKeyAccounts)
	router.POST("/api/v1/admin/accounts/:id/refresh", func(*gin.Context) { t.Fatal("unexpected full-admin route") })
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/1/refresh", nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, []string{"/backend-api/accounts/check/v4-2023-04-27", "/backend-api/subscriptions"}, requests)
	require.Equal(t, newExpiry, repo.account.GetCredential("subscription_expires_at"))
}
