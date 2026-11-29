//go:build unit

package service

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAntigravityRelayConnectionUsesForwardMapping(t *testing.T) {
	for _, tc := range []struct {
		name, requested, mapped string
		mapping                 map[string]any
		gemini                  bool
	}{
		{"public alias", "public-gemini", "gemini-2.5-flash", map[string]any{"public-gemini": "gemini-2.5-flash"}, true},
		{"wildcard", "gemini-custom-fast", "gemini-2.5-flash", map[string]any{"gemini-custom-*": "gemini-2.5-flash"}, true},
		{"native", "gemini-2.5-flash", "gemini-2.5-flash", nil, true},
		{"reverse Claude", "gemini-alias", "claude-sonnet-4-6", map[string]any{"gemini-alias": "claude-sonnet-4-6"}, false},
		{"wildcard Claude", "gemini-custom-fast", "claude-sonnet-4-6", map[string]any{"gemini-custom-*": "claude-sonnet-4-6"}, false},
		{"native Claude", "claude-sonnet-4-6", "claude-sonnet-4-6", nil, false},
		{"default model", "", "claude-sonnet-4-6", nil, false},
		{"one mapping only", "public-gemini", "gemini-2.5-flash", map[string]any{"public-gemini": "gemini-2.5-flash", "gemini-2.5-flash": "claude-sonnet-4-6"}, true},
		{"exact before wildcard", "public-gemini", "gemini-2.5-flash", map[string]any{"public-gemini": "gemini-2.5-flash", "public-*": "claude-sonnet-4-6"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n"
			if !tc.gemini {
				response = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			}
			stub := &geminiCompatHTTPUpstreamStub{response: &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response))}}
			svc := &AccountTestService{cfg: &config.Config{}, httpUpstream: stub}
			account := &Account{ID: 1, Platform: PlatformAntigravity, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "fixture", "base_url": "https://relay.example.com"}}
			if tc.mapping != nil {
				account.Credentials["model_mapping"] = tc.mapping
			}
			require.Equal(t, tc.mapped, resolveAccountUpstreamModel(account, antigravityConnectionTestModel(tc.requested)))
			c, rec := newGeminiNativeTestContext(t)
			require.NoError(t, svc.routeAntigravityTest(c, account, tc.requested, "hi"))
			require.NotNil(t, stub.lastReq)
			body, err := io.ReadAll(stub.lastReq.Body)
			require.NoError(t, err)
			if tc.gemini {
				require.Equal(t, "https://relay.example.com/antigravity/v1beta/models/"+tc.mapped+":streamGenerateContent?alt=sse", stub.lastReq.URL.String())
				require.True(t, gjson.GetBytes(body, "contents").IsArray())
				require.Equal(t, "fixture", stub.lastReq.Header.Get("x-goog-api-key"))
			} else {
				require.Equal(t, "https://relay.example.com/antigravity/v1/messages?beta=true", stub.lastReq.URL.String())
				require.Equal(t, tc.mapped, gjson.GetBytes(body, "model").String())
			}
			require.Contains(t, rec.Body.String(), `"success":true`)
			require.Contains(t, rec.Body.String(), `"model":"`+tc.mapped+`"`)
		})
	}
}

func TestAntigravityRelayConnectionRejectsUnmappedModel(t *testing.T) {
	stub := &geminiCompatHTTPUpstreamStub{}
	svc := &AccountTestService{cfg: &config.Config{}, httpUpstream: stub}
	account := &Account{Platform: PlatformAntigravity, Type: AccountTypeAPIKey, Credentials: map[string]any{"model_mapping": map[string]any{"public-gemini": "gemini-2.5-flash"}}}
	c, rec := newGeminiNativeTestContext(t)
	require.Error(t, svc.routeAntigravityTest(c, account, "gemini-unlisted", "hi"))
	require.Zero(t, stub.calls)
	require.Contains(t, rec.Body.String(), "Model is not supported by this account")
}
