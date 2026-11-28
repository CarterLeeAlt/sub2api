//go:build unit

package middleware

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRecovery_PanicLogContainsInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sink := initMiddlewareTestLogger(t)
	r := gin.New()
	r.Use(RequestLogger(), Logger(), Recovery())
	r.GET("/panic/:id", func(c *gin.Context) {
		panic("custom panic message password=fixture-secret")
	})
	r.GET("/stream-panic", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		_, _ = c.Writer.WriteString("data: started\n\n")
		c.Writer.Flush()
		panic("stream panic")
	})
	r.GET("/stream-failure", func(c *gin.Context) {
		service.MarkOpsStreamFailure(c, "api_error", "fixture", "Stream failed", http.StatusBadGateway)
		c.Status(http.StatusOK)
	})
	r.GET("/broken-pipe", func(c *gin.Context) {
		panic(&net.OpError{Err: &os.SyscallError{Err: errors.New("broken pipe")}})
	})
	r.GET("/admin/read", func(c *gin.Context) {
		response.ErrorFrom(c, errors.New("settings read failed password=fixture-secret"))
	})

	for _, tc := range []struct {
		path       string
		route      string
		status     int
		logs       int
		message    string
		committed  bool
		wantFailed bool
	}{
		{path: "/panic/7", route: "/panic/:id", status: 500, logs: 2, message: "http request panic recovered", wantFailed: true},
		{path: "/stream-panic", route: "/stream-panic", status: 200, logs: 2, message: "http request panic recovered", committed: true, wantFailed: true},
		{path: "/stream-failure", route: "/stream-failure", status: 200, logs: 1, wantFailed: true},
		{path: "/broken-pipe", route: "/broken-pipe", status: 200, logs: 2},
		{path: "/admin/read", route: "/admin/read", status: 500, logs: 2, message: "http request failed", wantFailed: true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			start := len(sink.list())
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
			require.Equal(t, tc.status, w.Code)
			require.NotContains(t, w.Body.String(), "fixture-secret")
			if tc.committed {
				require.Equal(t, "data: started\n\n", w.Body.String())
			}
			requestID := w.Header().Get(requestIDHeader)
			require.NotEmpty(t, requestID)
			entries := sink.list()[start:]
			require.Len(t, entries, tc.logs)
			for _, entry := range entries {
				require.Equal(t, requestID, entry.Fields["request_id"])
				require.Equal(t, tc.route, entry.Fields["route"])
				require.EqualValues(t, tc.status, entry.Fields["status_code"])
				if tc.wantFailed && entry.Message == "http request completed" {
					require.Equal(t, "failed", entry.Fields["request_outcome"])
				}
			}
			if tc.message != "" {
				entry := entries[0]
				require.Equal(t, tc.message, entry.Message)
				require.Equal(t, "error", entry.Level)
				require.NotContains(t, entry.Fields["error"], "fixture-secret")
				if tc.message == "http request panic recovered" {
					require.Equal(t, tc.committed, entry.Fields["response_committed"])
					require.Contains(t, entry.Fields["panic_stack"], "recovery_test.go")
				}
			}
		})
	}
}

func TestDirectSecurityAuditsIncludeRequestID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &auditCaptureRepository{}
	audit := service.NewAuditLogService(repo, nil)
	audit.Start()
	t.Cleanup(audit.Stop)
	settings := service.NewSettingService(&bmSettingRepo{values: map[string]string{service.SettingKeySessionBindingEnabled: "true"}}, nil)
	r := gin.New()
	r.Use(RequestLogger())
	r.GET("/session", func(c *gin.Context) {
		enforceSessionBinding(c, nil, settings, audit, &service.JWTClaims{UserID: 1, BindingHash: "old-network"})
	})
	r.GET("/admin", func(c *gin.Context) {
		authenticateScopedAdminRequest(c, "fixture-admin-key", nil, nil, audit)
	})
	requestIDs := make([]string, 0, 2)
	for _, path := range []string{"/session", "/admin"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusUnauthorized, w.Code)
		require.NotEmpty(t, w.Header().Get(requestIDHeader))
		requestIDs = append(requestIDs, w.Header().Get(requestIDHeader))
	}
	audit.Stop()
	require.Len(t, repo.logs, 2)
	require.Equal(t, service.AuditActionSessionBindingMismatch, repo.logs[0].Action)
	require.Equal(t, "admin.api_key.request", repo.logs[1].Action)
	for i, record := range repo.logs {
		require.Equal(t, requestIDs[i], record.RequestID)
		require.Equal(t, http.StatusUnauthorized, record.StatusCode)
	}
}

func TestRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name         string
		handler      gin.HandlerFunc
		wantHTTPCode int
		wantBody     response.Response
	}{
		{
			name: "panic_returns_standard_json_500",
			handler: func(c *gin.Context) {
				panic("boom")
			},
			wantHTTPCode: http.StatusInternalServerError,
			wantBody: response.Response{
				Code:    http.StatusInternalServerError,
				Message: infraerrors.UnknownMessage,
			},
		},
		{
			name: "no_panic_passthrough",
			handler: func(c *gin.Context) {
				response.Success(c, gin.H{"ok": true})
			},
			wantHTTPCode: http.StatusOK,
			wantBody: response.Response{
				Code:    0,
				Message: "success",
				Data:    map[string]any{"ok": true},
			},
		},
		{
			name: "panic_after_write_does_not_override_body",
			handler: func(c *gin.Context) {
				response.Success(c, gin.H{"ok": true})
				panic("boom")
			},
			wantHTTPCode: http.StatusOK,
			wantBody: response.Response{
				Code:    0,
				Message: "success",
				Data:    map[string]any{"ok": true},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := gin.New()
			r.Use(Recovery())
			r.GET("/t", tt.handler)

			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/t", nil)
			r.ServeHTTP(w, req)

			require.Equal(t, tt.wantHTTPCode, w.Code)

			var got response.Response
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			require.Equal(t, tt.wantBody, got)
		})
	}
}
