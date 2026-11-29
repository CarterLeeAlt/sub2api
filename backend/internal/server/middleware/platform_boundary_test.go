package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRequireGroupAssignmentPlatformBoundary(t *testing.T) {
	retired := []string{"gemini", "typesafe", "kimi", "minimax", "opencode_go", "command_code", "cline", "unknown", ""}
	allowed := append(domain.ConcretePlatformIDs(), domain.PlatformComposite)
	for _, platform := range append(retired, allowed...) {
		t.Run(platform, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			router := gin.New()
			groupID := int64(1)
			called := false
			router.Use(func(c *gin.Context) {
				c.Set(string(ContextKeyAPIKey), &service.APIKey{GroupID: &groupID, Group: &service.Group{ID: groupID, Platform: platform}})
			})
			router.Use(RequireGroupAssignment(nil, AnthropicErrorWriter))
			router.POST("/v1/messages", func(c *gin.Context) { called = true; c.Status(http.StatusNoContent) })
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
			require.Equal(t, domain.IsGroupPlatform(platform), called)
			if called {
				require.Equal(t, http.StatusNoContent, recorder.Code)
			} else {
				require.Equal(t, http.StatusBadRequest, recorder.Code)
			}
		})
	}
}
