//go:build unit

package routes

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPlatformPricingRegisteredAdminRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, fullAccess := range []bool{false, true} {
		keys := &scopedRouteKeys{}
		settings := service.NewSettingService(nil, nil)
		settings.SetScopedAdminKeyRepository(keys)
		key, _, err := settings.CreateScopedAdminKey(context.Background(), service.ScopedAdminKeyInput{Name: "pricing", Enabled: true, ConfirmFullAccess: fullAccess, Policy: adminaccess.Policy{FullAccess: fullAccess}}, 9)
		require.NoError(t, err)
		account := adminhandler.NewAccountHandler(&scopedRouteAccounts{t: t}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
		channel := adminhandler.NewChannelHandler(nil, nil, service.NewPricingService(nil, nil))
		auth := middleware.NewAdminAuthMiddleware(nil, service.NewUserService(&scopedRouteUsers{}, nil, nil, nil), settings, nil)
		r := gin.New()
		RegisterAdminRoutes(r.Group("/api/v1"), &handler.Handlers{Admin: &handler.AdminHandlers{Account: account, Channel: channel}}, auth, middleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() }), middleware.StepUpAuthMiddleware(func(c *gin.Context) { c.Next() }), nil, nil)
		for _, method := range []string{"GET", "POST"} {
			path := "/api/v1/admin/channels/pricing/platform"
			if method == "POST" {
				path += "/refresh"
			}
			for _, authenticated := range []bool{false, true} {
				req := httptest.NewRequest(method, path+"?platform=openai", nil)
				if authenticated {
					req.Header.Set("x-api-key", key)
				}
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				expected := 401
				if authenticated {
					expected = 403
					if fullAccess {
						expected = 200
					}
				}
				require.Equal(t, expected, w.Code, w.Body.String())
				if expected == 200 {
					require.Contains(t, w.Body.String(), `"platform":"openai"`)
					require.Contains(t, w.Body.String(), `"source":"upstream_builtin"`)
				}
			}
			if fullAccess {
				req := httptest.NewRequest(method, path+"?platform=anthropic", nil)
				req.Header.Set("x-api-key", key)
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				require.Equal(t, 400, w.Code)
			}
		}
	}
}
