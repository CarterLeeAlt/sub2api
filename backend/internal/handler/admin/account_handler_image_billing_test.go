package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAccountImageBillingModeBoundaries(t *testing.T) {
	const extra = `"extra":{"openai_image_billing_mode":false}`
	for _, tc := range []struct {
		name    string
		body    string
		handler func(*AccountHandler) gin.HandlerFunc
	}{
		{"create", `{"name":"test","platform":"openai","type":"apikey","credentials":{"api_key":"test"},` + extra + `}`, func(h *AccountHandler) gin.HandlerFunc { return h.Create }},
		{"batch", `{"accounts":[{"name":"test","platform":"openai","type":"apikey","credentials":{"api_key":"test"},` + extra + `}]}`, func(h *AccountHandler) gin.HandlerFunc { return h.BatchCreate }},
		{"import", `{"content":"token",` + extra + `}`, func(h *AccountHandler) gin.HandlerFunc { return h.ImportCodexSession }},
		{"oauth", `{"type":"oauth","credentials":{"access_token":"test"},` + extra + `}`, func(h *AccountHandler) gin.HandlerFunc { return h.ApplyOAuthCredentials }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStubAdminService()
			stub.getAccountResult = &service.Account{ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth}
			router := gin.New()
			router.POST("/accounts/:id", tc.handler(newTestAccountHandler(stub)))
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/accounts/1", bytes.NewBufferString(tc.body))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			var response struct {
				Reason string `json:"reason"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
			require.Equal(t, "OPENAI_IMAGE_BILLING_MODE_INVALID", response.Reason)
			require.Zero(t, stub.updateAccountCalls)
		})
	}
	t.Run("PAT import validates before token exchange", func(t *testing.T) {
		router := gin.New()
		router.POST("/pat", NewOpenAIOAuthHandler(nil, newStubAdminService(), nil, nil).CreateAccountFromCodexPAT)
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/pat", bytes.NewBufferString(`{"access_token":"token",`+extra+`}`))
		request.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Contains(t, recorder.Body.String(), "OPENAI_IMAGE_BILLING_MODE_INVALID")
	})
}
