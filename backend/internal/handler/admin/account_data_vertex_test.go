package admin

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAccountDataVertexHTTPRoundTrip(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	serviceKey := map[string]any{
		"type": "service_account", "project_id": "vertex-backup-test", "private_key_id": "test-key",
		"client_email": "test@vertex-backup-test.iam.gserviceaccount.com", "client_id": "123456789",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		"token_uri":   "https://oauth2.googleapis.com/token",
	}
	for _, encoding := range []string{"json string", "json object"} {
		t.Run(encoding, func(t *testing.T) {
			var credential any = serviceKey
			if encoding == "json string" {
				raw, err := json.Marshal(serviceKey)
				require.NoError(t, err)
				credential = string(raw)
			}
			original := service.Account{ID: 1, Name: "vertex-backup", Platform: service.PlatformAnthropic, Type: service.AccountTypeServiceAccount,
				Status: service.StatusActive, Concurrency: 3, Priority: 20,
				Credentials: map[string]any{
					"service_account_json": credential, "project_id": "vertex-backup-test", "location": "us-east5",
					"vertex_model_locations": map[string]any{"claude-sonnet-4-6": "global", "claude-opus-4-6": "europe-west1"},
					"model_mapping":          map[string]any{"public-claude": "claude-sonnet-4-6", "claude-premium-*": "claude-opus-4-6"},
				},
			}
			router, adminSvc := setupAccountDataRouter()
			adminSvc.accounts = []service.Account{original}
			exported := httptest.NewRecorder()
			router.ServeHTTP(exported, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/data", nil))
			require.Equal(t, http.StatusOK, exported.Code)
			var backup struct {
				Data DataPayload `json:"data"`
			}
			require.NoError(t, json.Unmarshal(exported.Body.Bytes(), &backup))
			require.Len(t, backup.Data.Accounts, 1)
			require.Equal(t, original.Credentials, backup.Data.Accounts[0].Credentials)
			body, err := json.Marshal(DataImportRequest{Data: backup.Data})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/data", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			imported := httptest.NewRecorder()
			router.ServeHTTP(imported, request)
			require.Equal(t, http.StatusOK, imported.Code)
			var result struct {
				Data DataImportResult `json:"data"`
			}
			require.NoError(t, json.Unmarshal(imported.Body.Bytes(), &result))
			require.Equal(t, 1, result.Data.AccountCreated, imported.Body.String())
			require.Zero(t, result.Data.AccountFailed)
			require.Empty(t, result.Data.Errors)
			require.Len(t, adminSvc.createdAccounts, 1)
			created := adminSvc.createdAccounts[0]
			require.Equal(t, original.Platform, created.Platform)
			require.Equal(t, original.Type, created.Type)
			require.Equal(t, original.Credentials, created.Credentials)
			require.Equal(t, original.Concurrency, created.Concurrency)
			require.Equal(t, original.Priority, created.Priority)
			restored := service.Account{ID: 2, Name: created.Name, Platform: created.Platform, Type: created.Type, Credentials: created.Credentials, Concurrency: created.Concurrency, Priority: created.Priority}
			require.True(t, restored.IsVertexServiceAccount())
			require.Equal(t, "vertex-backup-test", restored.VertexProjectID())
			require.Equal(t, "claude-sonnet-4-6", restored.GetMappedModel("public-claude"))
			require.Equal(t, "claude-opus-4-6", restored.GetMappedModel("claude-premium-latest"))
			require.Equal(t, "global", restored.VertexLocation("claude-sonnet-4-6"))
			require.Equal(t, "europe-west1", restored.VertexLocation("claude-opus-4-6"))
			require.Equal(t, "us-east5", restored.VertexLocation("other-model"))
			adminSvc.accounts = []service.Account{restored}
			reexported := httptest.NewRecorder()
			router.ServeHTTP(reexported, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/data", nil))
			require.Equal(t, http.StatusOK, reexported.Code)
			var roundTrip struct {
				Data DataPayload `json:"data"`
			}
			require.NoError(t, json.Unmarshal(reexported.Body.Bytes(), &roundTrip))
			require.Equal(t, backup.Data.Accounts, roundTrip.Data.Accounts)
		})
	}
}

func TestAccountDataImportPlatformAndTypeBoundary(t *testing.T) {
	for _, platform := range []string{"gemini", "typesafe", "opencode_go", "kimi", "minimax", "command_code", "cline", service.PlatformComposite, service.PlatformAnthropic} {
		t.Run(platform, func(t *testing.T) {
			router, adminSvc := setupAccountDataRouter()
			accountType := service.AccountTypeServiceAccount
			if platform == service.PlatformAnthropic {
				accountType = "unknown-type"
			}
			body, err := json.Marshal(DataImportRequest{Data: DataPayload{Proxies: []DataProxy{}, Accounts: []DataAccount{{Name: "invalid", Platform: platform, Type: accountType, Credentials: map[string]any{"service_account_json": "fixture"}}}}})
			require.NoError(t, err)
			request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/accounts/data", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusOK, recorder.Code)
			var result struct {
				Data DataImportResult `json:"data"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &result))
			require.Zero(t, result.Data.AccountCreated)
			require.Equal(t, 1, result.Data.AccountFailed)
			require.Len(t, result.Data.Errors, 1)
			require.Empty(t, adminSvc.createdAccounts)
		})
	}
}
