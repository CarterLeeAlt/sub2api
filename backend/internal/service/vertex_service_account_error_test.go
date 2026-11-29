//go:build unit

package service

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

const vertexAccountNotFoundTokenBody = `{"error":"invalid_grant","error_description":"Invalid grant: account not found"}`

func newVertexTokenTestAccount(t *testing.T) *Account {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)})
	saJSON, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "proj-1",
		"private_key_id": "kid-1",
		"private_key":    string(pemBytes),
		"client_email":   "svc@proj-1.iam.gserviceaccount.com",
	})
	require.NoError(t, err)
	return &Account{
		ID:       820,
		Platform: PlatformAnthropic,
		Type:     AccountTypeServiceAccount,
		Credentials: map[string]any{
			"service_account_json": string(saJSON),
			"project_id":           "proj-1",
			"location":             "global",
		},
	}
}

func useVertexTokenEndpoint(t *testing.T, status int, body string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	original := vertexServiceAccountTokenURL
	vertexServiceAccountTokenURL = server.URL
	t.Cleanup(func() { vertexServiceAccountTokenURL = original })
}

func TestExchangeVertexServiceAccountToken_AccountNotFoundIsRecognized(t *testing.T) {
	useVertexTokenEndpoint(t, http.StatusBadRequest, vertexAccountNotFoundTokenBody)
	key, err := parseVertexServiceAccountKey(newVertexTokenTestAccount(t))
	require.NoError(t, err)

	_, _, err = exchangeVertexServiceAccountToken(contextWithTestTimeout(t), key, "")

	require.EqualError(t, err, "service account token request returned 400: Invalid grant: account not found")
	tokenErr, ok := vertexServiceAccountNotFoundError(fmt.Errorf("build request: %w", err))
	require.True(t, ok)
	require.Equal(t, "invalid_grant", tokenErr.Code)
	require.Equal(t, "Invalid grant: account not found", tokenErr.Description)
}

func TestVertexServiceAccountNotFoundError_OnlyMatchesAccountNotFound(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"other_invalid_grant", &vertexTokenRequestError{StatusCode: 400, Code: "invalid_grant", Description: "Invalid JWT Signature."}},
		{"not_400", &vertexTokenRequestError{StatusCode: 401, Code: "invalid_grant", Description: "Invalid grant: account not found"}},
		{"other_code", &vertexTokenRequestError{StatusCode: 400, Code: "invalid_request", Description: "Invalid grant: account not found"}},
		{"server_error", &vertexTokenRequestError{StatusCode: 500, Message: "backend error"}},
		{"plain_error", errors.New("service account token request returned 400: Invalid grant: account not found")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ok := vertexServiceAccountNotFoundError(tt.err)
			require.False(t, ok)
		})
	}
}
