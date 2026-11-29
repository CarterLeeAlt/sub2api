package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/gemini"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAntigravityGeminiModelListUsesMappingsAndAllowlist(t *testing.T) {
	const groupID int64 = 45
	for _, tc := range []struct {
		name       string
		platform   string
		forced     bool
		allowlist  service.GroupModelAllowlist
		wantStatus int
	}{
		{name: "antigravity", platform: service.PlatformAntigravity, wantStatus: http.StatusOK},
		{name: "composite", platform: service.PlatformComposite, wantStatus: http.StatusOK},
		{name: "forced antigravity", platform: service.PlatformAnthropic, forced: true, wantStatus: http.StatusOK},
		{name: "exact and wildcard allowlist", platform: service.PlatformAntigravity, wantStatus: http.StatusOK,
			allowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"gemini-public", "gemini-custom-flash"}}},
		{name: "empty allowlist", platform: service.PlatformAntigravity, wantStatus: http.StatusOK,
			allowlist: service.GroupModelAllowlist{Enabled: true, Models: []string{"unknown"}}},
		{name: "unsupported platform", platform: service.PlatformOpenAI, wantStatus: http.StatusBadRequest},
		{name: "removed platform", platform: "gemini", wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGatewayModelsHandlerForTest(&gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{
				groupID: {
					{ID: 1, Platform: service.PlatformAntigravity, Credentials: map[string]any{"model_mapping": map[string]any{
						"gemini-public": "gemini-2.5-flash", "public-alias": "gemini-2.5-flash", "gemini-custom-*": "gemini-2.5-pro", "claude-private": "claude-sonnet-4-6", "gemini-named-claude": "claude-sonnet-4-6",
					}}},
					{ID: 2, Platform: service.PlatformOpenAI, Credentials: map[string]any{"model_mapping": map[string]any{"gemini-other-platform": "gemini-2.5-flash"}}},
				},
				groupID + 1: {{ID: 3, Platform: service.PlatformAntigravity, Credentials: map[string]any{"model_mapping": map[string]any{"gemini-other-group": "gemini-2.5-flash"}}}},
			}})
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
			id := groupID
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{GroupID: &id, Group: &service.Group{ID: id, Platform: tc.platform, ModelAllowlist: tc.allowlist}})
			if tc.forced {
				c.Set(string(middleware.ContextKeyForcePlatform), service.PlatformAntigravity)
			}
			h.GeminiV1BetaListModels(c)
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			if tc.wantStatus != http.StatusOK {
				return
			}
			var response gemini.ModelsListResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
			names := make([]string, 0, len(response.Models))
			for _, model := range response.Models {
				names = append(names, model.Name)
				require.Contains(t, model.SupportedGenerationMethods, "generateContent")
			}
			require.NotContains(t, names, "models/claude-private")
			require.NotContains(t, names, "models/gemini-named-claude")
			require.NotContains(t, names, "models/gemini-other-platform")
			require.NotContains(t, names, "models/gemini-other-group")
			if tc.name == "empty allowlist" {
				require.Empty(t, names)
			} else if tc.allowlist.Enabled {
				require.Equal(t, []string{"models/gemini-public", "models/gemini-custom-flash"}, names)
			} else {
				require.Contains(t, names, "models/gemini-public")
				require.Contains(t, names, "models/public-alias")
			}
		})
	}
}

func TestAntigravityGeminiModelsEmptyGroupAndMissingKey(t *testing.T) {
	h := newGatewayModelsHandlerForTest(&gatewayModelsAccountRepoStub{})
	for _, authenticated := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
		if authenticated {
			id := int64(42)
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{GroupID: &id, Group: &service.Group{ID: id, Platform: service.PlatformAntigravity}})
		}
		h.GeminiV1BetaListModels(c)
		if authenticated {
			require.Equal(t, http.StatusOK, rec.Code)
			require.JSONEq(t, `{"models":[]}`, rec.Body.String())
		} else {
			require.Equal(t, http.StatusUnauthorized, rec.Code)
		}
	}
}

func TestAntigravityGeminiModelDetailMatchesAccountProtocol(t *testing.T) {
	for _, tc := range []struct {
		name, accountType, model string
		mapping                  map[string]any
		wantStatus               int
	}{
		{"oauth bare variant", service.AccountTypeOAuth, "gemini-3.8-flash", map[string]any{"gemini-3.8-flash-high": "gemini-3.8-flash-high"}, http.StatusOK},
		{"oauth unknown alias", service.AccountTypeOAuth, "custom", map[string]any{"custom": "relay-custom"}, http.StatusNotFound},
		{"api key custom target", service.AccountTypeAPIKey, "custom", map[string]any{"custom": "relay-custom"}, http.StatusOK},
		{"api key bare variant absent", service.AccountTypeAPIKey, "gemini-custom-flash", map[string]any{"gemini-custom-flash-high": "gemini-custom-flash-high"}, http.StatusNotFound},
		{"api key claude target", service.AccountTypeAPIKey, "custom", map[string]any{"custom": "claude-sonnet-4-6"}, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newGatewayModelsHandlerForTest(&gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{
				4: {{ID: 1, Platform: service.PlatformAntigravity, Type: tc.accountType, Credentials: map[string]any{"model_mapping": tc.mapping}}},
			}})
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/v1beta/models/"+tc.model, nil)
			c.Params = gin.Params{{Key: "model", Value: tc.model}}
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{Group: &service.Group{ID: 4, Platform: service.PlatformAntigravity}})
			h.GeminiV1BetaGetModel(c)
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
		})
	}
}

func TestAntigravityGeminiCompositeModelDetail(t *testing.T) {
	for _, platform := range []string{service.PlatformAntigravity, service.PlatformComposite} {
		for _, model := range []string{"public-alias", "gemini-custom-flash", "route-alias", "claude-private", "unknown"} {
			h := newGatewayModelsHandlerForTest(&gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{
				4: {{ID: 1, Platform: service.PlatformAntigravity, Credentials: map[string]any{"model_mapping": map[string]any{
					"public-alias": "gemini-2.5-flash", "gemini-custom-*": "gemini-2.5-pro", "claude-private": "claude-sonnet-4-6",
				}}}},
			}}, &gatewayModelsRouteRepoStub{routes: []service.CompositeModelRoute{
				{ID: 1, Enabled: true, PublicModel: "route-alias", UpstreamModel: "public-alias", TargetPlatform: service.PlatformAntigravity, MatchType: service.CompositeRouteMatchExact, Endpoint: service.CompositeRouteEndpointGemini},
			}})
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/v1beta/models/"+model, nil)
			c.Params = gin.Params{{Key: "model", Value: model}}
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{Group: &service.Group{ID: 4, Platform: platform}})
			h.GeminiV1BetaGetModel(c)
			if model == "public-alias" || model == "gemini-custom-flash" || (model == "route-alias" && platform == service.PlatformComposite) {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), "models/"+model)
			} else {
				require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			}
		}
	}
}
