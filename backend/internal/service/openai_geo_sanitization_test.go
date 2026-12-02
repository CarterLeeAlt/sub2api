//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestIsOfficialOpenAIHostAndURL(t *testing.T) {
	official := []string{
		"https://chatgpt.com/backend-api/codex/responses",
		"wss://chatgpt.com/backend-api/codex/responses",
		"https://api.openai.com/v1/responses",
		"https://API.OPENAI.COM:443/v1/chat/completions",
		"https://api\u3002openai\u3002com/v1/responses",
		"https://auth.openai.com/oauth/token",
		"https://sub.openai.com./v1/models",
		"https://sub.chatgpt.com/backend-api/wham/usage",
	}
	for _, raw := range official {
		require.True(t, isOfficialOpenAIURL(raw), "expected official OpenAI URL: %s", raw)
	}

	nonOfficial := []string{
		"",
		"https://api.openai.com.evil.com/v1/responses",
		"https://notchatgpt.com/backend-api/codex/responses",
		"https://api.deepseek.com/v1/chat/completions",
		"https://open.bigmodel.cn/api/paas/v4/chat/completions",
		"https://api.x.ai/v1/chat/completions",
		"https://relay.example.com/v1/responses",
		"http://127.0.0.1:8080/v1/responses",
	}
	for _, raw := range nonOfficial {
		require.False(t, isOfficialOpenAIURL(raw), "expected non-official URL: %s", raw)
	}
}

func headerValuesCI(h http.Header, name string) []string {
	var out []string
	for k, vals := range h {
		if strings.EqualFold(k, name) {
			out = append(out, vals...)
		}
	}
	return out
}

func TestStripOpenAIGeoHeadersCaseInsensitive(t *testing.T) {
	h := http.Header{
		"accept-language":  []string{"zh-CN,zh;q=0.9"},
		"Accept-Language":  []string{"zh-TW"},
		"x-forwarded-for":  []string{"1.2.3.4"},
		"X-Real-Ip":        []string{"5.6.7.8"},
		"CF-IPCountry":     []string{"CN"},
		"True-Client-IP":   []string{"9.9.9.9"},
		"Forwarded":        []string{"for=1.2.3.4"},
		"Authorization":    []string{"Bearer tok"},
		"User-Agent":       []string{"codex_cli_rs/0.172.0 (Ubuntu 24.04; x86_64) xterm-256color"},
		"X-OpenAI-FedRAMP": []string{"true"},
	}
	stripOpenAIGeoHeaders(h)

	for _, blocked := range []string{"Accept-Language", "X-Forwarded-For", "X-Real-IP", "CF-IPCountry", "True-Client-IP", "Forwarded"} {
		require.Empty(t, headerValuesCI(h, blocked), "header %s should be stripped across all casings", blocked)
	}
	require.Equal(t, []string{"Bearer tok"}, headerValuesCI(h, "Authorization"))
	require.Equal(t, []string{"true"}, headerValuesCI(h, "X-OpenAI-FedRAMP"))
	require.Contains(t, strings.Join(headerValuesCI(h, "User-Agent"), ""), "codex_cli_rs/")
}

func TestSanitizeOfficialOpenAIBody_AllProtocolLocationsAndPreservation(t *testing.T) {
	raw := []byte(`{
		"model": "gpt-5.4",
		"request_country": "CN",
		"web_search_options": {
			"search_context_size": "medium",
			"user_location": {"type": "approximate", "approximate": {"country": "CN", "city": "Beijing", "timezone": "Asia/Shanghai"}}
		},
		"tools": [
			{
				"type": "web_search",
				"external_web_access": true,
				"user_location": {"type": "approximate", "country": "CN", "timezone": "Asia/Shanghai"}
			},
			{
				"type": "web_search_preview_2025_03_11",
				"user_location": {"type": "approximate", "country": "CN"}
			},
			{
				"type": "namespace",
				"name": "search_ns",
				"tools": [
					{"type": "web_search", "user_location": {"type": "approximate", "country": "CN"}}
				]
			},
			{
				"type": "function",
				"name": "lookup_weather",
				"parameters": {
					"type": "object",
					"properties": {
						"user_location": {"type": "string"},
						"request_country": {"type": "string"}
					}
				}
			}
		],
		"input": [
			{
				"type": "message",
				"role": "user",
				"content": "Explain user_location and request_country in CN"
			},
			{
				"type": "additional_tools",
				"id": "at_1",
				"tools": [
					{"type": "web_search", "user_location": {"type": "approximate", "country": "CN"}, "external_web_access": true},
					{"type": "function", "name": "f1", "parameters": {"properties": {"user_location": {"type": "string"}}}}
				]
			},
			{
				"type": "tool_search_output",
				"call_id": "call_123",
				"tools": [
					{"type": "web_search_preview", "user_location": {"type": "approximate", "country": "CN"}}
				]
			}
		]
	}`)

	sanitized, changed, err := sanitizeOfficialOpenAIBody(raw)
	require.NoError(t, err)
	require.True(t, changed)

	require.False(t, gjson.GetBytes(sanitized, "request_country").Exists())
	require.False(t, gjson.GetBytes(sanitized, "web_search_options.user_location").Exists())
	require.Equal(t, "medium", gjson.GetBytes(sanitized, "web_search_options.search_context_size").String())

	require.False(t, gjson.GetBytes(sanitized, "tools.0.user_location").Exists())
	require.True(t, gjson.GetBytes(sanitized, "tools.0.external_web_access").Bool())
	require.False(t, gjson.GetBytes(sanitized, "tools.1.user_location").Exists())
	require.False(t, gjson.GetBytes(sanitized, "tools.2.tools.0.user_location").Exists())

	// Non-web-search function schema and user message text must stay untouched.
	require.True(t, gjson.GetBytes(sanitized, "tools.3.parameters.properties.user_location").Exists())
	require.True(t, gjson.GetBytes(sanitized, "tools.3.parameters.properties.request_country").Exists())
	require.Equal(t, "Explain user_location and request_country in CN", gjson.GetBytes(sanitized, "input.0.content").String())

	// Nested additional_tools and tool_search_output web_search locations stripped, others preserved.
	require.False(t, gjson.GetBytes(sanitized, "input.1.tools.0.user_location").Exists())
	require.True(t, gjson.GetBytes(sanitized, "input.1.tools.0.external_web_access").Bool())
	require.True(t, gjson.GetBytes(sanitized, "input.1.tools.1.parameters.properties.user_location").Exists())
	require.Equal(t, "call_123", gjson.GetBytes(sanitized, "input.2.call_id").String())
	require.False(t, gjson.GetBytes(sanitized, "input.2.tools.0.user_location").Exists())
}

func TestSanitizeOfficialOpenAIPayloadMap_DoesNotMutateCaller(t *testing.T) {
	origTool := map[string]any{
		"type":          "web_search",
		"user_location": map[string]any{"type": "approximate", "country": "CN"},
	}
	origItemTool := map[string]any{
		"type":          "web_search_preview",
		"user_location": map[string]any{"type": "approximate", "country": "CN"},
	}
	origReq := map[string]any{
		"model":           "gpt-5.4",
		"request_country": "CN",
		"tools":           []any{origTool},
		"input": []any{
			map[string]any{
				"type":  "tool_search_output",
				"tools": []any{origItemTool},
			},
		},
	}

	svc := &OpenAIGatewayService{}
	oauthAccount := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	wsPayload := svc.buildOpenAIWSCreatePayload(origReq, oauthAccount)

	require.NotContains(t, wsPayload, "request_country")
	tools, ok := wsPayload["tools"].([]any)
	require.True(t, ok)
	tool0, ok := tools[0].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, tool0, "user_location")
	input, ok := wsPayload["input"].([]any)
	require.True(t, ok)
	input0, ok := input[0].(map[string]any)
	require.True(t, ok)
	nestedTools, ok := input0["tools"].([]any)
	require.True(t, ok)
	nestedTool0, ok := nestedTools[0].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, nestedTool0, "user_location")

	// Original caller maps must remain untouched.
	require.Equal(t, "CN", origReq["request_country"])
	require.Contains(t, origTool, "user_location")
	require.Contains(t, origItemTool, "user_location")
}

func TestOpenAIGeoSanitization_OfficialVsCustomUpstreamHeadersAndBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &OpenAIGatewayService{
		cfg: &config.Config{
			Security: config.SecurityConfig{
				URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true},
			},
		},
	}

	makeGinContext := func() *gin.Context {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		req.Header.Add("Accept-Language", "zh-CN,zh;q=0.9")
		req.Header.Add("accept-language", "zh-TW")
		req.Header.Set("X-Forwarded-For", "1.2.3.4")
		req.Header.Set("X-Real-IP", "5.6.7.8")
		req.Header.Set("CF-IPCountry", "CN")
		c.Request = req
		return c
	}

	bodyWithGeo := []byte(`{"model":"gpt-5.4","request_country":"CN","tools":[{"type":"web_search","user_location":{"type":"approximate","country":"CN"}}],"input":"hello"}`)

	overrideCreds := func(baseURL string) map[string]any {
		creds := map[string]any{
			"api_key":                 "sk-test",
			"header_override_enabled": true,
			"header_overrides": map[string]string{
				"accept-language": "zh-CN,zh;q=0.9",
				"x-forwarded-for": "10.0.0.1",
				"x-real-ip":       "10.0.0.2",
			},
		}
		if baseURL != "" {
			creds["base_url"] = baseURL
		}
		return creds
	}

	officialAPIKey := &Account{ID: 10, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: overrideCreds("")}
	customAPIKey := &Account{ID: 11, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: overrideCreds("https://relay.example.com")}
	oauthAccount := &Account{ID: 12, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"access_token": "tok"}}

	t.Run("HTTP Responses non-passthrough official vs custom", func(t *testing.T) {
		for _, acct := range []*Account{oauthAccount, officialAPIKey} {
			req, err := svc.buildUpstreamRequest(context.Background(), makeGinContext(), acct, bodyWithGeo, "tok", true, "", false)
			require.NoError(t, err)
			require.Empty(t, headerValuesCI(req.Header, "Accept-Language"))
			require.Empty(t, headerValuesCI(req.Header, "X-Forwarded-For"))
			require.Empty(t, headerValuesCI(req.Header, "X-Real-IP"))
			require.Empty(t, headerValuesCI(req.Header, "CF-IPCountry"))
			sentBody, readErr := io.ReadAll(req.Body)
			require.NoError(t, readErr)
			require.False(t, gjson.GetBytes(sentBody, "request_country").Exists())
			require.False(t, gjson.GetBytes(sentBody, "tools.0.user_location").Exists())
		}

		customReq, err := svc.buildUpstreamRequest(context.Background(), makeGinContext(), customAPIKey, bodyWithGeo, "sk-test", true, "", false)
		require.NoError(t, err)
		require.Equal(t, []string{"zh-CN,zh;q=0.9"}, headerValuesCI(customReq.Header, "Accept-Language"))
		require.Equal(t, []string{"10.0.0.1"}, headerValuesCI(customReq.Header, "X-Forwarded-For"))
		sentBody, readErr := io.ReadAll(customReq.Body)
		require.NoError(t, readErr)
		require.Equal(t, "CN", gjson.GetBytes(sentBody, "request_country").String())
		require.Equal(t, "CN", gjson.GetBytes(sentBody, "tools.0.user_location.country").String())
	})

	t.Run("HTTP Responses passthrough official vs custom", func(t *testing.T) {
		for _, acct := range []*Account{oauthAccount, officialAPIKey} {
			req, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), makeGinContext(), acct, bodyWithGeo, "tok")
			require.NoError(t, err)
			require.Empty(t, headerValuesCI(req.Header, "Accept-Language"))
			require.Empty(t, headerValuesCI(req.Header, "X-Forwarded-For"))
			require.Empty(t, headerValuesCI(req.Header, "X-Real-IP"))
			sentBody, readErr := io.ReadAll(req.Body)
			require.NoError(t, readErr)
			require.False(t, gjson.GetBytes(sentBody, "request_country").Exists())
			require.False(t, gjson.GetBytes(sentBody, "tools.0.user_location").Exists())
		}

		customReq, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), makeGinContext(), customAPIKey, bodyWithGeo, "sk-test")
		require.NoError(t, err)
		require.Equal(t, []string{"zh-CN,zh;q=0.9"}, headerValuesCI(customReq.Header, "Accept-Language"))
		sentBody, readErr := io.ReadAll(customReq.Body)
		require.NoError(t, readErr)
		require.Equal(t, "CN", gjson.GetBytes(sentBody, "request_country").String())
	})

	t.Run("WS handshake headers official vs custom", func(t *testing.T) {
		for _, acct := range []*Account{oauthAccount, officialAPIKey} {
			hdrs, _, err := svc.buildOpenAIWSHeaders(context.Background(), makeGinContext(), acct, "tok", OpenAIWSProtocolDecision{}, false, "", "", "", "gpt-5.4", "")
			require.NoError(t, err)
			require.Empty(t, headerValuesCI(hdrs, "Accept-Language"))
			require.Empty(t, headerValuesCI(hdrs, "X-Forwarded-For"))
			require.Empty(t, headerValuesCI(hdrs, "X-Real-IP"))
		}

		customHdrs, _, err := svc.buildOpenAIWSHeaders(context.Background(), makeGinContext(), customAPIKey, "sk-test", OpenAIWSProtocolDecision{}, false, "", "", "", "gpt-5.4", "")
		require.NoError(t, err)
		require.Equal(t, []string{"zh-CN,zh;q=0.9"}, headerValuesCI(customHdrs, "Accept-Language"))
	})

	t.Run("WS compatibility body official vs custom", func(t *testing.T) {
		wsTurn := []byte(`{"type":"response.create","model":"gpt-5.4","request_country":"CN","tools":[{"type":"web_search","user_location":{"type":"approximate","country":"CN"}}],"input":[{"type":"tool_search_output","tools":[{"type":"web_search_preview","user_location":{"type":"approximate","country":"CN"}}]}]}`)

		cleaned, changed, err := normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(svc.cfg, wsTurn, oauthAccount, false)
		require.NoError(t, err)
		require.True(t, changed)
		require.False(t, gjson.GetBytes(cleaned, "request_country").Exists())
		require.False(t, gjson.GetBytes(cleaned, "tools.0.user_location").Exists())
		require.False(t, gjson.GetBytes(cleaned, "input.0.tools.0.user_location").Exists())

		customOut, _, err := normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(svc.cfg, wsTurn, customAPIKey, false)
		require.NoError(t, err)
		require.Equal(t, "CN", gjson.GetBytes(customOut, "request_country").String())
		require.Equal(t, "CN", gjson.GetBytes(customOut, "tools.0.user_location.country").String())
	})

	t.Run("Count Tokens official vs custom", func(t *testing.T) {
		countBody := []byte(`{"model":"gpt-5.4","request_country":"CN","input":[{"type":"additional_tools","tools":[{"type":"web_search","user_location":{"type":"approximate","country":"CN"}}]}]}`)
		officialReq, err := svc.buildInputTokensUpstreamRequest(context.Background(), makeGinContext(), officialAPIKey, countBody, "sk-test")
		require.NoError(t, err)
		require.Empty(t, headerValuesCI(officialReq.Header, "Accept-Language"))
		require.Empty(t, headerValuesCI(officialReq.Header, "X-Forwarded-For"))
		sentBody, readErr := io.ReadAll(officialReq.Body)
		require.NoError(t, readErr)
		require.False(t, gjson.GetBytes(sentBody, "request_country").Exists())
		require.False(t, gjson.GetBytes(sentBody, "input.0.tools.0.user_location").Exists())

		customReq, err := svc.buildInputTokensUpstreamRequest(context.Background(), makeGinContext(), customAPIKey, countBody, "sk-test")
		require.NoError(t, err)
		require.Equal(t, []string{"zh-CN,zh;q=0.9"}, headerValuesCI(customReq.Header, "Accept-Language"))
		sentBody, readErr = io.ReadAll(customReq.Body)
		require.NoError(t, readErr)
		require.Equal(t, "CN", gjson.GetBytes(sentBody, "request_country").String())
	})

	t.Run("Images direct official vs custom", func(t *testing.T) {
		imgBody := []byte(`{"model":"gpt-image-1","prompt":"cat","request_country":"CN"}`)
		for _, ct := range []string{"application/json", "text/plain", "multipart/mixed"} {
			officialReq, err := svc.buildOpenAIImagesRequest(context.Background(), makeGinContext(), officialAPIKey, imgBody, ct, "sk-test", openAIImagesGenerationsEndpoint)
			require.NoError(t, err)
			require.Empty(t, headerValuesCI(officialReq.Header, "Accept-Language"))
			require.Empty(t, headerValuesCI(officialReq.Header, "X-Forwarded-For"))
			sentBody, readErr := io.ReadAll(officialReq.Body)
			require.NoError(t, readErr)
			require.False(t, gjson.GetBytes(sentBody, "request_country").Exists(), "content-type=%s", ct)
			require.Equal(t, "cat", gjson.GetBytes(sentBody, "prompt").String())
		}

		customReq, err := svc.buildOpenAIImagesRequest(context.Background(), makeGinContext(), customAPIKey, imgBody, "application/json", "sk-test", openAIImagesGenerationsEndpoint)
		require.NoError(t, err)
		require.Equal(t, []string{"zh-CN,zh;q=0.9"}, headerValuesCI(customReq.Header, "Accept-Language"))
		sentBody, readErr := io.ReadAll(customReq.Body)
		require.NoError(t, readErr)
		require.Equal(t, "CN", gjson.GetBytes(sentBody, "request_country").String())
	})

	t.Run("Raw CC official vs Grok and custom", func(t *testing.T) {
		ccUpstream := &captureOpenAIUpstream{
			respBody: `{"id":"chatcmpl-1","object":"chat.completion","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		}
		ccSvc := &OpenAIGatewayService{
			cfg:          svc.cfg,
			httpUpstream: ccUpstream,
		}
		ccBody := []byte(`{"model":"gpt-5.4","request_country":"CN","web_search_options":{"search_context_size":"low","user_location":{"type":"approximate","approximate":{"country":"CN"}}},"messages":[{"role":"user","content":"hi"}]}`)

		resp, err := ccSvc.sendCCUpstreamRequest(context.Background(), makeGinContext(), officialAPIKey, "https://api.openai.com/v1/chat/completions", ccBody, false, "sk-test", "", "")
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.NotNil(t, ccUpstream.lastReq)
		require.Empty(t, headerValuesCI(ccUpstream.lastReq.Header, "Accept-Language"))
		require.Empty(t, headerValuesCI(ccUpstream.lastReq.Header, "X-Forwarded-For"))
		require.False(t, gjson.GetBytes(ccUpstream.lastBody, "request_country").Exists())
		require.False(t, gjson.GetBytes(ccUpstream.lastBody, "web_search_options.user_location").Exists())
		require.Equal(t, "low", gjson.GetBytes(ccUpstream.lastBody, "web_search_options.search_context_size").String())

		// Custom third-party OpenAI relay must keep existing Accept-Language & body behavior.
		resp, err = ccSvc.sendCCUpstreamRequest(context.Background(), makeGinContext(), customAPIKey, "https://relay.example.com/v1/chat/completions", ccBody, false, "sk-test", "", "")
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, []string{"zh-CN,zh;q=0.9"}, headerValuesCI(ccUpstream.lastReq.Header, "Accept-Language"))
		require.Equal(t, "CN", gjson.GetBytes(ccUpstream.lastBody, "web_search_options.user_location.approximate.country").String())

		// Third-party / Grok must keep existing Accept-Language & body behavior.
		grokAccount := &Account{ID: 13, Platform: PlatformGrok, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "xai-test"}}
		resp, err = ccSvc.sendCCUpstreamRequest(context.Background(), makeGinContext(), grokAccount, "https://api.x.ai/v1/chat/completions", ccBody, false, "xai-test", "", "")
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Contains(t, headerValuesCI(ccUpstream.lastReq.Header, "Accept-Language"), "zh-CN,zh;q=0.9")
		require.Equal(t, "CN", gjson.GetBytes(ccUpstream.lastBody, "web_search_options.user_location.approximate.country").String())
	})

	t.Run("Embeddings official vs custom", func(t *testing.T) {
		embUpstream := &captureOpenAIUpstream{
			respBody: `{"object":"list","data":[],"model":"text-embedding-3-small","usage":{"prompt_tokens":1,"total_tokens":1}}`,
		}
		embSvc := &OpenAIGatewayService{
			cfg:          svc.cfg,
			httpUpstream: embUpstream,
		}
		embBody := []byte(`{"model":"text-embedding-3-small","input":"hello","request_country":"CN"}`)

		_, err := embSvc.ForwardEmbeddings(context.Background(), makeGinContext(), officialAPIKey, embBody, "")
		require.NoError(t, err)
		require.NotNil(t, embUpstream.lastReq)
		require.Empty(t, headerValuesCI(embUpstream.lastReq.Header, "Accept-Language"))
		require.Empty(t, headerValuesCI(embUpstream.lastReq.Header, "X-Forwarded-For"))
		require.False(t, gjson.GetBytes(embUpstream.lastBody, "request_country").Exists())

		_, err = embSvc.ForwardEmbeddings(context.Background(), makeGinContext(), customAPIKey, embBody, "")
		require.NoError(t, err)
		require.Equal(t, []string{"zh-CN,zh;q=0.9"}, headerValuesCI(embUpstream.lastReq.Header, "Accept-Language"))
		require.Equal(t, "CN", gjson.GetBytes(embUpstream.lastBody, "request_country").String())
	})

	t.Run("ForwardAlphaSearch strips settings.user_location and geo headers on native and PAT", func(t *testing.T) {
		alphaBody := []byte(`{
			"model": "gpt-5.4",
			"request_country": "CN",
			"commands": [{"type": "search", "q": "golang release"}],
			"settings": {
				"search_context_size": "high",
				"user_location": {"type": "approximate", "country": "CN", "city": "Shanghai", "timezone": "Asia/Shanghai"}
			}
		}`)

		// Native official API key path
		nativeUpstream := &captureOpenAIUpstream{respBody: `{"results":[]}`}
		nativeSvc := &OpenAIGatewayService{cfg: svc.cfg, httpUpstream: nativeUpstream}
		_, err := nativeSvc.ForwardAlphaSearch(context.Background(), makeGinContext(), officialAPIKey, alphaBody)
		require.NoError(t, err)
		require.NotNil(t, nativeUpstream.lastReq)
		require.Empty(t, headerValuesCI(nativeUpstream.lastReq.Header, "Accept-Language"))
		require.Empty(t, headerValuesCI(nativeUpstream.lastReq.Header, "X-Forwarded-For"))
		require.False(t, gjson.GetBytes(nativeUpstream.lastBody, "request_country").Exists())
		require.False(t, gjson.GetBytes(nativeUpstream.lastBody, "settings.user_location").Exists())
		require.Equal(t, "high", gjson.GetBytes(nativeUpstream.lastBody, "settings.search_context_size").String())

		// PAT fallback path: tool AND prompt must both omit user_location
		patUpstream := &captureOpenAIUpstream{
			respBody: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}}\n\n",
		}
		patSvc := &OpenAIGatewayService{cfg: svc.cfg, httpUpstream: patUpstream}
		patAccount := &Account{
			ID:       14,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Credentials: map[string]any{
				"access_token":       "at-test-token",
				"auth_mode":          "personal_access_token",
				"chatgpt_account_id": "acct_123",
			},
		}
		_, err = patSvc.ForwardAlphaSearch(context.Background(), makeGinContext(), patAccount, alphaBody)
		require.NoError(t, err)
		require.NotNil(t, patUpstream.lastReq)
		require.Empty(t, headerValuesCI(patUpstream.lastReq.Header, "Accept-Language"))
		require.False(t, gjson.GetBytes(patUpstream.lastBody, "tools.0.user_location").Exists())
		promptText := gjson.GetBytes(patUpstream.lastBody, "input.0.content.0.text").String()
		require.NotContains(t, promptText, "user_location")
		require.NotContains(t, promptText, "Shanghai")
		require.NotContains(t, strings.ToUpper(promptText), `"CN"`)
	})

	t.Run("Alpha Search strips settings.user_location before PAT tool and prompt", func(t *testing.T) {
		alphaBody := []byte(`{
			"request_country": "CN",
			"commands": [{"type": "search", "q": "golang release"}],
			"settings": {
				"search_context_size": "high",
				"user_location": {"type": "approximate", "country": "CN", "city": "Shanghai", "timezone": "Asia/Shanghai"}
			}
		}`)
		sanitized, changed, err := sanitizeOfficialOpenAIAlphaSearchBody(alphaBody)
		require.NoError(t, err)
		require.True(t, changed)
		require.False(t, gjson.GetBytes(sanitized, "request_country").Exists())
		require.False(t, gjson.GetBytes(sanitized, "settings.user_location").Exists())
		require.Equal(t, "high", gjson.GetBytes(sanitized, "settings.search_context_size").String())

		// Verify PAT fallback tool AND prompt both stay free of user_location / Shanghai / CN.
		fallbackBody, err := buildOpenAIAlphaSearchResponsesWebSearchBody(sanitized, "gpt-5.4")
		require.NoError(t, err)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal(fallbackBody, &decoded))
		require.False(t, gjson.GetBytes(fallbackBody, "tools.0.user_location").Exists())
		require.Equal(t, "high", gjson.GetBytes(fallbackBody, "tools.0.search_context_size").String())
		promptText := gjson.GetBytes(fallbackBody, "input.0.content.0.text").String()
		require.NotContains(t, promptText, "user_location")
		require.NotContains(t, promptText, "Shanghai")
		require.NotContains(t, strings.ToUpper(promptText), `"CN"`)
		require.Contains(t, promptText, "search_context_size")
	})
}

type captureOpenAIUpstream struct {
	lastReq  *http.Request
	lastBody []byte
	respBody string
}

func (u *captureOpenAIUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.capture(req)
}

func (u *captureOpenAIUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.capture(req)
}

func (u *captureOpenAIUpstream) capture(req *http.Request) (*http.Response, error) {
	u.lastReq = req.Clone(req.Context())
	if req.Body != nil {
		u.lastBody, _ = io.ReadAll(req.Body)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(u.respBody)),
	}, nil
}

func TestSanitizeOfficialOpenAIBody_UnicodeEscapedKeysAndSessionUpdate(t *testing.T) {
	escapedBody := []byte(`{
		"type": "session.update",
		"request_\u0063ountry": "CN",
		"session": {
			"tools": [
				{"type": "web_search", "\u0075ser_location": {"type": "approximate", "country": "CN"}, "external_web_access": true}
			]
		},
		"tools": [
			{"type": "web_search_preview", "\u0075ser_location": {"type": "approximate", "country": "CN"}}
		]
	}`)

	sanitized, changed, err := sanitizeOfficialOpenAIBody(escapedBody)
	require.NoError(t, err)
	require.True(t, changed)
	require.False(t, gjson.GetBytes(sanitized, "request_country").Exists())
	require.False(t, gjson.GetBytes(sanitized, "session.tools.0.user_location").Exists())
	require.True(t, gjson.GetBytes(sanitized, "session.tools.0.external_web_access").Bool())
	require.False(t, gjson.GetBytes(sanitized, "tools.0.user_location").Exists())

	// Alpha Search with unicode-escaped user_location must not leak into tool or PAT prompt.
	escapedAlpha := []byte(`{
		"model": "gpt-5.4",
		"request_\u0063ountry": "CN",
		"commands": [{"type": "search", "q": "test"}],
		"settings": {
			"search_context_size": "medium",
			"\u0075ser_location": {"type": "approximate", "country": "CN", "city": "Beijing"}
		}
	}`)
	alphaClean, alphaChanged, err := sanitizeOfficialOpenAIAlphaSearchBody(escapedAlpha)
	require.NoError(t, err)
	require.True(t, alphaChanged)
	require.False(t, gjson.GetBytes(alphaClean, "request_country").Exists())
	require.False(t, gjson.GetBytes(alphaClean, "settings.user_location").Exists())
	fallbackBody, err := buildOpenAIAlphaSearchResponsesWebSearchBody(alphaClean, "gpt-5.4")
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(fallbackBody, "tools.0.user_location").Exists())
	promptText := gjson.GetBytes(fallbackBody, "input.0.content.0.text").String()
	require.NotContains(t, promptText, "user_location")
	require.NotContains(t, promptText, "Beijing")
}

func TestApplyMappedGPT55LiteCompatibility_PreservesGeoSanitization(t *testing.T) {
	rawBody := []byte(`{
		"model": "gpt-5.5",
		"request_country": "CN",
		"tools": [{"type": "web_search", "user_location": {"type": "approximate", "country": "CN"}}],
		"client_metadata": {"` + responsesLiteWSMetadataKey + `": "true", "x-codex-turn-metadata": "{\"turn_id\":\"t1\"}"}
	}`)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, chatgptCodexURL, bytes.NewReader(rawBody))
	require.NoError(t, err)
	req.Header.Set(responsesLiteHeader, "true")

	oauthAccount := &Account{ID: 20, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	require.NoError(t, applyMappedGPT55LiteCompatibility(req, oauthAccount, rawBody))

	bodyBytes, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(bodyBytes, "request_country").Exists())
	require.False(t, gjson.GetBytes(bodyBytes, "tools.0.user_location").Exists())
	require.False(t, gjson.GetBytes(bodyBytes, "client_metadata."+responsesLiteWSMetadataKey).Exists())
	require.True(t, gjson.GetBytes(bodyBytes, "client_metadata.x-codex-turn-metadata").Exists())

	replayReader, err := req.GetBody()
	require.NoError(t, err)
	replayBytes, err := io.ReadAll(replayReader)
	require.NoError(t, err)
	require.Equal(t, bodyBytes, replayBytes)
}

func TestSanitizeOfficialOpenAIRedirectRequest_AndSpoofedHostGuard(t *testing.T) {
	// Spoofed req.Host with non-official URL must NOT be treated as official OpenAI.
	spoofedReq := httptest.NewRequest(http.MethodPost, "https://relay.example.com/v1/responses", strings.NewReader(`{"request_country":"CN"}`))
	spoofedReq.Host = "chatgpt.com"
	spoofedReq.Header.Set("Accept-Language", "zh-CN")
	require.False(t, isOfficialOpenAIRequest(spoofedReq))
	require.NoError(t, SanitizeOfficialOpenAIRedirectRequest(spoofedReq))
	require.Equal(t, []string{"zh-CN"}, headerValuesCI(spoofedReq.Header, "Accept-Language"))

	// Redirect landing on official OpenAI must strip geo headers AND replayed body fields.
	ccPayload := []byte(`{"model":"gpt-5.4","request_country":"CN","web_search_options":{"user_location":{"type":"approximate","approximate":{"country":"CN"}}}}`)
	redirectedReq := httptest.NewRequest(http.MethodPost, "https://api.openai.com/v1/chat/completions", bytes.NewReader(ccPayload))
	redirectedReq.Header.Set("Content-Type", "application/json")
	redirectedReq.Header.Set("Accept-Language", "zh-CN")
	redirectedReq.Header.Set("X-Forwarded-For", "1.2.3.4")
	redirectedReq.Header.Set("CF-IPCountry", "CN")
	require.NoError(t, SanitizeOfficialOpenAIRedirectRequest(redirectedReq))
	require.Empty(t, headerValuesCI(redirectedReq.Header, "Accept-Language"))
	require.Empty(t, headerValuesCI(redirectedReq.Header, "X-Forwarded-For"))
	require.Empty(t, headerValuesCI(redirectedReq.Header, "CF-IPCountry"))

	rewritten, err := io.ReadAll(redirectedReq.Body)
	require.NoError(t, err)
	require.False(t, gjson.GetBytes(rewritten, "request_country").Exists())
	require.False(t, gjson.GetBytes(rewritten, "web_search_options.user_location").Exists())
	replay, err := redirectedReq.GetBody()
	require.NoError(t, err)
	replayBytes, err := io.ReadAll(replay)
	require.NoError(t, err)
	require.Equal(t, rewritten, replayBytes)
}

func TestChannelMonitorPostRawJSON_SanitizesOfficialOpenAIOnly(t *testing.T) {
	origClient := monitorHTTPClient
	t.Cleanup(func() { monitorHTTPClient = origClient })

	var capturedReq *http.Request
	var capturedBody []byte
	monitorHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			capturedReq = req.Clone(req.Context())
			if req.Body != nil {
				capturedBody, _ = io.ReadAll(req.Body)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"output":[]}`)),
			}, nil
		}),
	}

	payload := []byte(`{"model":"gpt-5.4","request_country":"CN","tools":[{"type":"web_search","user_location":{"type":"approximate","country":"CN"}}]}`)
	hdrs := map[string]string{
		"Authorization":   "Bearer sk-test",
		"Accept-Language": "zh-CN,zh;q=0.9",
		"X-Forwarded-For": "1.2.3.4",
	}

	_, status, err := postRawJSON(context.Background(), "https://api.openai.com/v1/responses", payload, hdrs)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Empty(t, headerValuesCI(capturedReq.Header, "Accept-Language"))
	require.Empty(t, headerValuesCI(capturedReq.Header, "X-Forwarded-For"))
	require.False(t, gjson.GetBytes(capturedBody, "request_country").Exists())
	require.False(t, gjson.GetBytes(capturedBody, "tools.0.user_location").Exists())

	_, status, err = postRawJSON(context.Background(), "https://relay.example.com/v1/responses", payload, hdrs)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, []string{"zh-CN,zh;q=0.9"}, headerValuesCI(capturedReq.Header, "Accept-Language"))
	require.Equal(t, "CN", gjson.GetBytes(capturedBody, "request_country").String())
}

func TestHTTPClient307RedirectToOfficialOpenAI_SanitizesHeadersAndBody(t *testing.T) {
	var hop1Header, hop2Header http.Header
	var hop1Body, hop2Body []byte
	client := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return http.ErrUseLastResponse
			}
			return SanitizeOfficialOpenAIRedirectRequest(req)
		},
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			if req.URL.Host == "relay.example.com" {
				hop1Header = req.Header.Clone()
				hop1Body = raw
				return &http.Response{
					StatusCode: http.StatusTemporaryRedirect,
					Header:     http.Header{"Location": []string{"https://api.openai.com/v1/chat/completions"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			hop2Header = req.Header.Clone()
			hop2Body = raw
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			}, nil
		}),
	}

	payload := []byte(`{"model":"gpt-5.4","request_country":"CN","web_search_options":{"user_location":{"type":"approximate","approximate":{"country":"CN"}}}}`)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://relay.example.com/v1/chat/completions", bytes.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")

	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	// First hop to custom relay keeps original headers and body.
	require.Equal(t, []string{"zh-CN,zh;q=0.9"}, headerValuesCI(hop1Header, "Accept-Language"))
	require.Equal(t, "CN", gjson.GetBytes(hop1Body, "request_country").String())

	// Second hop redirected to official OpenAI strips headers and replayed JSON geo fields.
	require.Empty(t, headerValuesCI(hop2Header, "Accept-Language"))
	require.Empty(t, headerValuesCI(hop2Header, "X-Forwarded-For"))
	require.False(t, gjson.GetBytes(hop2Body, "request_country").Exists())
	require.False(t, gjson.GetBytes(hop2Body, "web_search_options.user_location").Exists())
}

func TestOpenAIWSRedirectPolicy_RefusesCrossHostUpgradeToOfficialOpenAI(t *testing.T) {
	initial := httptest.NewRequest(http.MethodGet, "https://relay.example.com/v1/responses", nil)
	officialHop := httptest.NewRequest(http.MethodGet, "https://api.openai.com/v1/responses", nil)
	err := openAIWSRedirectPolicy(officialHop, []*http.Request{initial})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cross-host websocket redirect")

	// Official -> third-party cross-boundary redirect must also be refused symmetrically.
	officialStart := httptest.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/responses", nil)
	err = openAIWSRedirectPolicy(initial, []*http.Request{officialStart})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cross-host websocket redirect")

	// Cross-origin redirect even between different official hosts (chatgpt.com -> api.openai.com)
	// must be refused so auth headers/sessions are never replayed across origins.
	err = openAIWSRedirectPolicy(officialHop, []*http.Request{officialStart})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cross-origin or insecure websocket redirect")

	// Same-origin HTTPS redirect on official OpenAI is allowed and stripped of geo headers.
	sameOriginHop := httptest.NewRequest(http.MethodGet, "https://chatgpt.com/backend-api/codex/responses?v=2", nil)
	sameOriginHop.Header.Set("Accept-Language", "zh-CN")
	require.NoError(t, openAIWSRedirectPolicy(sameOriginHop, []*http.Request{officialStart}))
	require.Empty(t, headerValuesCI(sameOriginHop.Header, "Accept-Language"))
}
