//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCodexConformance_CanonicalUAAndQuotaHeaders(t *testing.T) {
	require.NotContains(t, codexCLIUserAgent, "22.4.0")
	require.Contains(t, codexCLIUserAgent, "(Ubuntu 24.04; x86_64) xterm-256color")
	require.Equal(t, "0.172.0", codexCLIVersion)

	headers := buildCodexCommonHeaders("tok-123", "acct-abc", true, "")
	require.Equal(t, "Bearer tok-123", headers["authorization"])
	require.Equal(t, "acct-abc", headers["chatgpt-account-id"])
	require.Equal(t, openai.CodexDefaultOriginator, headers["originator"])
	require.True(t, strings.HasPrefix(headers["user-agent"], "codex_cli_rs/"))
	require.Equal(t, "application/json", headers["accept"])
	require.Equal(t, "true", headers["x-openai-fedramp"])
	require.NotContains(t, headers, "openai-beta")
	require.NotContains(t, headers, "oai-language")
	require.NotContains(t, headers, "sec-fetch-site")
	require.NotContains(t, headers, "sec-fetch-mode")
	require.NotContains(t, headers, "sec-fetch-dest")
	require.NotContains(t, headers, "priority")
}

func TestCodexConformance_SessionAndWindowIDFormatAlignment(t *testing.T) {
	account := &Account{
		ID:       42,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-1",
			"chatgpt_user_id":    "member-1",
		},
	}

	rawSession := "sess-raw-123"
	headerSession := isolateOpenAIUpstreamSessionID(7, account, rawSession)
	bodySession := scopeCodexAccountIdentityValue(account, 7, "session", rawSession)
	require.Equal(t, bodySession, headerSession)
	_, err := uuid.Parse(headerSession)
	require.NoError(t, err, "OAuth session_id header must be a 36-char UUIDv4 matching body prompt_cache_key")

	scopedThread := scopeCodexAccountIdentityValue(account, 7, "thread", "thread-xyz")
	scopedWindow := scopeCodexAccountIdentityValue(account, 7, "window", "thread-xyz:3")
	require.Equal(t, scopedThread+":3", scopedWindow, "window_id must preserve <scoped_thread_id>:<generation>")

	for _, hdr := range []string{"session-id", "thread-id", "turn-id", "x-client-request-id"} {
		require.True(t, openaiAllowedHeaders[hdr], "openaiAllowedHeaders missing %s", hdr)
		require.True(t, openaiPassthroughAllowedHeaders[hdr], "openaiPassthroughAllowedHeaders missing %s", hdr)
	}
}

func TestCodexConformance_NormalizeCodexToolsDeletesLeftoverFunctionKey(t *testing.T) {
	body := map[string]any{
		"tools": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        "lookup_weather",
					"description": "Fetch weather",
					"parameters":  map[string]any{"type": "object"},
					"strict":      true,
				},
			},
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"description": "missing name should be dropped",
				},
			},
		},
	}

	modified := normalizeCodexTools(body)
	require.True(t, modified)
	tools, ok := body["tools"].([]any)
	require.True(t, ok)
	require.Len(t, tools, 1)
	tool, ok := tools[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "lookup_weather", tool["name"])
	require.Equal(t, "Fetch weather", tool["description"])
	require.Equal(t, true, tool["strict"])
	require.NotContains(t, tool, "function")
}

func TestCodexConformance_QuotaBackgroundCoalescingAndResetCreditReuse(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	recentFetchedAt := now.Add(-2 * time.Minute).Format(time.RFC3339Nano)
	cachedCreditExp := now.Add(48 * time.Hour).Format(time.RFC3339)
	freshCreditExp := now.Add(72 * time.Hour).Format(time.RFC3339)
	account := &Account{
		ID:       301,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-301",
			"chatgpt_user_id":    "member-301",
		},
		Extra: map[string]any{
			openaiQuotaResetCreditsKey: map[string]any{
				"available_count": 3,
				"credits":         []map[string]any{{"expires_at": cachedCreditExp}},
				"fetched_at":      recentFetchedAt,
			},
		},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{301: account}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-301"}}
	tokenProvider := NewOpenAITokenProvider(repo, tokenCache, nil)

	var usageCalls atomic.Int32
	var creditCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			usageCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account_id": "workspace-301",
				"user_id":    "member-301",
				"rate_limit": map[string]any{
					"allowed":        true,
					"primary_window": map[string]any{"used_percent": 15, "limit_window_seconds": 18000, "reset_after_seconds": 3600},
				},
			})
		case "/backend-api/wham/rate-limit-reset-credits":
			creditCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available_count": 4,
				"credits":         []map[string]any{{"expires_at": freshCreditExp}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc := NewOpenAIQuotaService(repo, nil, tokenProvider, newQuotaRedirectingFactory(srv), nil)

	// 1. Background refresh reuses fresh (<10m) reset-credit snapshot and skips /rate-limit-reset-credits.
	bg1, err := svc.QueryUsageBackground(ctx, 301)
	require.NoError(t, err)
	require.NotNil(t, bg1.RateLimitResetCredits)
	require.Equal(t, 3, bg1.RateLimitResetCredits.AvailableCount)
	require.True(t, bg1.resetCreditsReused)
	require.Equal(t, int32(1), usageCalls.Load())
	require.Equal(t, int32(0), creditCalls.Load())

	// 2. Immediate follow-up (<15s) coalesces without hitting upstream again.
	bg2, err := svc.QueryUsageBackground(ctx, 301)
	require.NoError(t, err)
	require.Equal(t, 3, bg2.RateLimitResetCredits.AvailableCount)
	require.Equal(t, int32(1), usageCalls.Load())

	// 3. Explicit manual QueryUsage bypasses 15s coalesce and fetches fresh reset credits.
	manual, err := svc.QueryUsage(ctx, 301)
	require.NoError(t, err)
	require.Equal(t, 4, manual.RateLimitResetCredits.AvailableCount)
	require.False(t, manual.resetCreditsReused)
	require.Equal(t, int32(2), usageCalls.Load())
	require.Equal(t, int32(1), creditCalls.Load())
}

func TestCodexConformance_WSProxyClientIsolationAndReadLimit(t *testing.T) {
	require.Equal(t, int64(64*1024*1024), openAIWSMessageReadLimitBytes)

	dialer, ok := newDefaultOpenAIWSClientDialer().(*coderOpenAIWSClientDialer)
	require.True(t, ok)
	cA, err := dialer.proxyHTTPClientForAccount("http://127.0.0.1:8080", "acct-A")
	require.NoError(t, err)
	cB, err := dialer.proxyHTTPClientForAccount("http://127.0.0.1:8080", "acct-B")
	require.NoError(t, err)
	cA2, err := dialer.proxyHTTPClientForAccount("http://127.0.0.1:8080", "acct-A")
	require.NoError(t, err)
	require.Same(t, cA, cA2)
	require.NotSame(t, cA, cB, "different ChatGPT accounts sharing a proxy must not share a WS proxy HTTP client")
}

type stubOAuthRefreshClientForConformance struct {
	tokenResp *openai.TokenResponse
}

func (s *stubOAuthRefreshClientForConformance) ExchangeCode(context.Context, string, string, string, string, string) (*openai.TokenResponse, error) {
	return s.tokenResp, nil
}

func (s *stubOAuthRefreshClientForConformance) RefreshToken(context.Context, string, string) (*openai.TokenResponse, error) {
	return s.tokenResp, nil
}

func (s *stubOAuthRefreshClientForConformance) RefreshTokenWithClientID(context.Context, string, string, string) (*openai.TokenResponse, error) {
	return s.tokenResp, nil
}

func TestCodexConformance_OAuthRefreshSkipsRedundantWebCallsWhenConfirmed(t *testing.T) {
	var webCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	origCheck := chatGPTAccountsCheckURL
	origSub := chatGPTSubscriptionsURL
	chatGPTAccountsCheckURL = srv.URL + "/accounts/check"
	chatGPTSubscriptionsURL = srv.URL + "/subscriptions"
	defer func() {
		chatGPTAccountsCheckURL = origCheck
		chatGPTSubscriptionsURL = origSub
	}()

	oauthSvc := NewOpenAIOAuthService(nil, &stubOAuthRefreshClientForConformance{
		tokenResp: &openai.TokenResponse{
			AccessToken:  "fresh-access",
			RefreshToken: "fresh-refresh",
			ExpiresIn:    3600,
		},
	})
	oauthSvc.SetPrivacyClientFactory(newQuotaRedirectingFactory(srv))

	futureExp := time.Now().UTC().Add(10 * 24 * time.Hour).Format(time.RFC3339)
	nextCheck := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	account := &Account{
		ID:       88,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"refresh_token":              "old-refresh",
			"plan_type":                  "team",
			"subscription_expires_at":    futureExp,
			"subscription_next_check_at": nextCheck,
		},
		Extra: map[string]any{
			"privacy_mode": PrivacyModeTrainingOff,
		},
	}

	info, err := oauthSvc.RefreshAccountToken(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, PrivacyModeTrainingOff, info.PrivacyMode)
	require.Equal(t, "team", info.PlanType)
	require.Equal(t, futureExp, info.SubscriptionExpiresAt)
	require.Zero(t, webCalls.Load(), "confirmed training_off + unexpired subscription must not trigger redundant web calls on refresh")

	// When privacy_mode is NOT yet training_off, refresh MUST still attempt privacy opt-out.
	account.Extra["privacy_mode"] = ""
	info2, err := oauthSvc.RefreshAccountToken(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, PrivacyModeTrainingOff, info2.PrivacyMode)
	require.Equal(t, int32(1), webCalls.Load(), "unconfirmed account must still run privacy opt-out PATCH")
}

func makeConformanceTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(claims)
	require.NoError(t, err)
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

type scopeCapturingOAuthClient struct {
	mu               sync.Mutex
	lastRefreshScope string
	tokenResp        *openai.TokenResponse
}

func (s *scopeCapturingOAuthClient) ExchangeCode(context.Context, string, string, string, string, string) (*openai.TokenResponse, error) {
	return s.tokenResp, nil
}

func (s *scopeCapturingOAuthClient) RefreshToken(ctx context.Context, _, _ string) (*openai.TokenResponse, error) {
	s.mu.Lock()
	s.lastRefreshScope = openai.OAuthClientScopeFromContext(ctx)
	s.mu.Unlock()
	return s.tokenResp, nil
}

func (s *scopeCapturingOAuthClient) RefreshTokenWithClientID(ctx context.Context, _, _, _ string) (*openai.TokenResponse, error) {
	s.mu.Lock()
	s.lastRefreshScope = openai.OAuthClientScopeFromContext(ctx)
	s.mu.Unlock()
	return s.tokenResp, nil
}

func TestCodexConformance_NormalizeCodexToolsHandlesHybridToolWithTopLevelName(t *testing.T) {
	body := map[string]any{
		"tools": []any{
			map[string]any{
				"type": "function",
				"name": "hybrid_tool",
				"function": map[string]any{
					"name":        "nested_ignored_name",
					"description": "Filled from nested function",
					"parameters":  map[string]any{"type": "object"},
					"strict":      true,
				},
			},
		},
	}

	modified := normalizeCodexTools(body)
	require.True(t, modified)
	tools, ok := body["tools"].([]any)
	require.True(t, ok)
	require.Len(t, tools, 1)
	tool, ok := tools[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "hybrid_tool", tool["name"])
	require.Equal(t, "Filled from nested function", tool["description"])
	require.Equal(t, true, tool["strict"])
	require.NotContains(t, tool, "function", "hybrid tool must strip leftover nested function key")
}

func TestCodexConformance_OAuthRefreshScopeIsolationAndPlanChangeRequeriesSubscription(t *testing.T) {
	var subCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "subscriptions") {
			subCalls.Add(1)
			_, _ = w.Write([]byte(`{"plan_type":"pro","active_until":"2027-06-01T00:00:00Z"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	origCheck := chatGPTAccountsCheckURL
	origSub := chatGPTSubscriptionsURL
	chatGPTAccountsCheckURL = srv.URL + "/accounts/check"
	chatGPTSubscriptionsURL = srv.URL + "/subscriptions"
	defer func() {
		chatGPTAccountsCheckURL = origCheck
		chatGPTSubscriptionsURL = origSub
	}()

	var scopesMu sync.Mutex
	var capturedScopes []string
	scopedFactory := func(scope, proxyURL string) (*req.Client, error) {
		scopesMu.Lock()
		capturedScopes = append(capturedScopes, scope)
		scopesMu.Unlock()
		return newQuotaRedirectingFactory(srv)(proxyURL)
	}

	idToken := makeConformanceTestJWT(t, map[string]any{
		"email": "user@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "ws-plan-change",
			"chatgpt_user_id":    "user-plan-change",
			"chatgpt_plan_type":  "pro",
		},
	})
	oauthClient := &scopeCapturingOAuthClient{
		tokenResp: &openai.TokenResponse{
			AccessToken:  "fresh-access",
			RefreshToken: "fresh-refresh",
			IDToken:      idToken,
			ExpiresIn:    3600,
		},
	}
	oauthSvc := NewOpenAIOAuthService(nil, oauthClient)
	oauthSvc.SetScopedPrivacyClientFactory(scopedFactory)

	futureExp := time.Now().UTC().Add(10 * 24 * time.Hour).Format(time.RFC3339)
	account := &Account{
		ID:       901,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"refresh_token":           "old-refresh",
			"chatgpt_account_id":      "ws-plan-change",
			"plan_type":               "plus",
			"subscription_expires_at": futureExp,
		},
		Extra: map[string]any{
			"privacy_mode": PrivacyModeTrainingOff,
		},
	}

	info, err := oauthSvc.RefreshAccountToken(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, "acct:901", oauthClient.lastRefreshScope, "token refresh must propagate per-account OAuth scope")
	require.Equal(t, int32(1), subCalls.Load(), "plan_type change in refreshed ID token must re-query subscription")
	require.Equal(t, "pro", info.PlanType)
	require.Equal(t, "2027-06-01T00:00:00Z", info.SubscriptionExpiresAt)
	scopesMu.Lock()
	require.NotEmpty(t, capturedScopes, "subscription query must use account-scoped privacy client")
	for _, sc := range capturedScopes {
		require.Equal(t, "acct:901", sc, "every subscription/check call must use account-scoped privacy client")
	}
	scopesMu.Unlock()
}

func TestCodexConformance_WSProxyClientIsolatesSameWorkspaceDifferentAccounts(t *testing.T) {
	dialer, ok := newDefaultOpenAIWSClientDialer().(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	ctxA := withOpenAIWSAccountScope(context.Background(), 501)
	ctxB := withOpenAIWSAccountScope(context.Background(), 502)
	scopeA := openAIWSAccountScopeFromContext(ctxA)
	scopeB := openAIWSAccountScopeFromContext(ctxB)
	require.Equal(t, "acct:501", scopeA)
	require.Equal(t, "acct:502", scopeB)

	clientA, err := dialer.proxyHTTPClientForAccount("http://127.0.0.1:8080", scopeA)
	require.NoError(t, err)
	clientB, err := dialer.proxyHTTPClientForAccount("http://127.0.0.1:8080", scopeB)
	require.NoError(t, err)
	require.NotSame(t, clientA, clientB, "different accounts in the same workspace must get distinct WS proxy clients")
}

func TestCodexConformance_NativeHTTPOnlyPromptCacheKeyAndWSDeviceNoDoubleHash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := &Account{
		ID:          4510,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc-4510",
			"chatgpt_user_id":    "chatgpt-user-4510",
		},
		Extra: map[string]any{
			codexFingerprintModeExtraKey: string(codexFingerprintDevice),
			codexFingerprintSeedExtraKey: testCodexFingerprintSeed,
		},
	}

	// 1. Native HTTP Forward with ONLY prompt_cache_key (no session header / client_metadata.session_id).
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "opencode/1.2.3")
	c.Set("api_key", &APIKey{ID: 55})

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid-native"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}}
	svc := &OpenAIGatewayService{
		cfg:           &config.Config{},
		httpUpstream:  upstream,
		toolCorrector: NewCodexToolCorrector(),
	}
	reqBody := []byte(`{"model":"gpt-5.6-codex","stream":true,"prompt_cache_key":"client-only-pck-1","input":[{"type":"message","role":"user","content":"hi"}]}`)
	_, err := svc.Forward(context.Background(), c, account, reqBody)
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)

	bodyPCK := gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String()
	hdrSessionID := upstream.lastReq.Header.Get("session_id")
	require.NotEmpty(t, bodyPCK)
	require.NotEqual(t, "client-only-pck-1", bodyPCK)
	require.Equal(t, bodyPCK, hdrSessionID, "native HTTP with only prompt_cache_key must match header session_id and body prompt_cache_key")
	_, parseErr := uuid.Parse(hdrSessionID)
	require.NoError(t, parseErr)

	// 2. WS device mode must NOT double-hash prompt_cache_key when building WS headers.
	wsCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	wsCtx.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	wsCtx.Set("api_key", &APIKey{ID: 55})
	rawWSFrame := []byte(`{"type":"response.create","model":"gpt-5.6-codex","prompt_cache_key":"client-only-pck-1"}`)
	scopedWSFrame, changed, scopeErr := applyCodexAccountIdentityClientMetadataRaw(rawWSFrame, account, 55, "")
	require.NoError(t, scopeErr)
	require.True(t, changed)

	fpIDs := resolveCodexFingerprintIDsFromRequest(account, wsCtx.Request.Header)
	require.NotNil(t, fpIDs)
	require.Equal(t, codexFingerprintDevice, fpIDs.mode)
	stageCodexFingerprintIDs(wsCtx, fpIDs)
	fpFrame, _, fpErr := applyCodexFingerprintClientMetadataRaw(scopedWSFrame, fpIDs)
	require.NoError(t, fpErr)

	// Pass raw client prompt_cache_key to buildOpenAIWSHeaders (never the already-scoped frame key).
	wsHeaders, _, hdrErr := svc.buildOpenAIWSHeaders(
		context.Background(), wsCtx, account, "oauth-token",
		OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2},
		true, "", "", "client-only-pck-1", "gpt-5.6-codex", "",
	)
	require.NoError(t, hdrErr)
	require.Equal(t, gjson.GetBytes(fpFrame, "prompt_cache_key").String(), wsHeaders.Get("session_id"), "WS device mode must keep header session_id aligned with body prompt_cache_key without double-hashing")
	require.Equal(t, hdrSessionID, wsHeaders.Get("session_id"), "HTTP and WS device mode must derive the exact same session_id")
}

func TestCodexConformance_ChatAndMessagesSessionConvergenceNoOverwrite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := &Account{
		ID:          4520,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Status:      StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc-4520",
			"chatgpt_user_id":    "chatgpt-user-4520",
		},
		Extra: map[string]any{
			codexFingerprintModeExtraKey: string(codexFingerprintSession),
			codexFingerprintSeedExtraKey: testCodexFingerprintSeed,
		},
	}

	sseBody := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n"

	// 1. Real ForwardChatCompletions in session convergence mode.
	chatUpstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid-chat"}},
		Body:       io.NopCloser(strings.NewReader(sseBody)),
	}}
	chatSvc := &OpenAIGatewayService{
		cfg:           &config.Config{},
		httpUpstream:  chatUpstream,
		toolCorrector: NewCodexToolCorrector(),
	}
	chatCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	chatCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(nil))
	chatCtx.Request.Header.Set("session-id", "raw-chat-session")
	chatCtx.Set("api_key", &APIKey{ID: 77})
	chatBody := []byte(`{"model":"gpt-5.6-codex","stream":false,"prompt_cache_key":"raw-chat-cache","messages":[{"role":"user","content":"hello"}]}`)
	_, err := chatSvc.ForwardAsChatCompletions(context.Background(), chatCtx, account, chatBody, "raw-chat-cache", "")
	require.NoError(t, err)
	require.NotNil(t, chatUpstream.lastReq)

	expectedConvergedSession := resolveConvergedSessionID(testCodexFingerprintSeed)
	require.Equal(t, expectedConvergedSession, chatUpstream.lastReq.Header.Get("session_id"))
	require.Equal(t, expectedConvergedSession, chatUpstream.lastReq.Header.Get("session-id"))
	require.Equal(t, expectedConvergedSession, gjson.GetBytes(chatUpstream.lastBody, "client_metadata.session_id").String())
	require.Equal(t, expectedConvergedSession, gjson.GetBytes(chatUpstream.lastBody, "prompt_cache_key").String())

	// 2. Real ForwardAsAnthropic in session convergence mode.
	msgUpstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid-msg"}},
		Body:       io.NopCloser(strings.NewReader(sseBody)),
	}}
	msgSvc := &OpenAIGatewayService{
		cfg:           &config.Config{},
		httpUpstream:  msgUpstream,
		toolCorrector: NewCodexToolCorrector(),
	}
	msgCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
	msgCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(nil))
	msgCtx.Request.Header.Set("session-id", "raw-msg-session")
	msgCtx.Set("api_key", &APIKey{ID: 77})
	msgBody := []byte(`{"model":"gpt-5.6-codex","max_tokens":64,"metadata":{"user_id":"user_1_account__session_msg-123"},"messages":[{"role":"user","content":"hello"}]}`)
	_, err = msgSvc.ForwardAsAnthropic(context.Background(), msgCtx, account, msgBody, "raw-msg-cache", "")
	require.NoError(t, err)
	require.NotNil(t, msgUpstream.lastReq)

	require.Equal(t, expectedConvergedSession, msgUpstream.lastReq.Header.Get("session_id"))
	require.Equal(t, expectedConvergedSession, msgUpstream.lastReq.Header.Get("session-id"))
	require.Equal(t, expectedConvergedSession, gjson.GetBytes(msgUpstream.lastBody, "client_metadata.session_id").String())
}

func TestCodexConformance_FingerprintTurnIDHeaderAndWSMultiTurnRefresh(t *testing.T) {
	account := newTestOAuthAccount(4530, map[string]any{
		codexFingerprintModeExtraKey: string(codexFingerprintSession),
	})
	clientHeaders := http.Header{}
	clientHeaders.Set("session-id", "client-ws-session")

	turn1IDs := resolveCodexFingerprintIDsFromRequest(account, clientHeaders)
	require.NotNil(t, turn1IDs)

	// 1. Independent turn-id header and conversation_id header must converge.
	h := http.Header{}
	h.Set("turn-id", "client-turn-1")
	h.Set("conversation_id", "client-conv-1")
	h.Set("x-codex-turn-metadata", `{"turn_id":"client-turn-1","sandbox":"seatbelt"}`)
	applyCodexFingerprintHeaders(h, turn1IDs)
	require.Equal(t, turn1IDs.turnID, h.Get("turn-id"))
	require.Equal(t, turn1IDs.sessionID, h.Get("conversation_id"))
	var meta map[string]any
	require.NoError(t, json.Unmarshal([]byte(h.Get("x-codex-turn-metadata")), &meta))
	require.Equal(t, turn1IDs.turnID, meta["turn_id"])

	// 2. Turn 1 body rewrite captures turn 1 originalBodySessionID; Turn 2 via forNextTurn
	// must keep installation/session/thread/window stable while minting a fresh turnID,
	// fresh turnStartedAtUnixMs, and resetting originalBodySessionIDCaptured.
	frame1 := []byte(`{"type":"response.create","prompt_cache_key":"sess-t1","client_metadata":{"session_id":"sess-t1","turn_id":"raw-t1"}}`)
	out1, changed1, err := applyCodexFingerprintClientMetadataRaw(frame1, turn1IDs)
	require.NoError(t, err)
	require.True(t, changed1)
	require.Equal(t, turn1IDs.sessionID, gjson.GetBytes(out1, "prompt_cache_key").String())
	require.Equal(t, turn1IDs.turnID, gjson.GetBytes(out1, "client_metadata.turn_id").String())

	turn2Time := time.UnixMilli(turn1IDs.turnStartedAtUnixMs + 2500)
	turn2IDs := turn1IDs.forNextTurn(turn2Time)
	require.Equal(t, turn1IDs.installationID, turn2IDs.installationID)
	require.Equal(t, turn1IDs.sessionID, turn2IDs.sessionID)
	require.Equal(t, turn1IDs.threadID, turn2IDs.threadID)
	require.Equal(t, turn1IDs.windowID, turn2IDs.windowID)
	require.NotEqual(t, turn1IDs.turnID, turn2IDs.turnID)
	require.Equal(t, turn2Time.UnixMilli(), turn2IDs.turnStartedAtUnixMs)

	frame2 := []byte(`{"type":"response.create","prompt_cache_key":"sess-t2","client_metadata":{"session_id":"sess-t2","turn_id":"raw-t2"}}`)
	out2, changed2, err := applyCodexFingerprintClientMetadataRaw(frame2, turn2IDs)
	require.NoError(t, err)
	require.True(t, changed2)
	require.Equal(t, turn2IDs.sessionID, gjson.GetBytes(out2, "prompt_cache_key").String(), "turn 2 must re-capture body session_id to converge prompt_cache_key")
	require.Equal(t, turn2IDs.turnID, gjson.GetBytes(out2, "client_metadata.turn_id").String())
}

func TestCodexConformance_QuotaResetGenerationBlocksStaleInFlightWriteback(t *testing.T) {
	ctx := context.Background()
	account := &Account{
		ID:       310,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-310",
			"chatgpt_user_id":    "member-310",
		},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{310: account}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-310"}}
	tokenProvider := NewOpenAITokenProvider(repo, tokenCache, nil)

	preResetStarted := make(chan struct{})
	releasePreReset := make(chan struct{})
	var usageCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			callNo := usageCalls.Add(1)
			if callNo == 1 {
				close(preResetStarted)
				<-releasePreReset
				_ = json.NewEncoder(w).Encode(map[string]any{
					"account_id": "workspace-310",
					"user_id":    "member-310",
					"rate_limit": map[string]any{
						"allowed":        true,
						"primary_window": map[string]any{"used_percent": 95, "limit_window_seconds": 18000, "reset_after_seconds": 3600},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account_id": "workspace-310",
				"user_id":    "member-310",
				"rate_limit": map[string]any{
					"allowed":        true,
					"primary_window": map[string]any{"used_percent": 5, "limit_window_seconds": 18000, "reset_after_seconds": 18000},
				},
			})
		case "/backend-api/wham/rate-limit-reset-credits":
			_ = json.NewEncoder(w).Encode(map[string]any{"available_count": 2, "credits": []any{}})
		case "/backend-api/wham/rate-limit-reset-credits/consume":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "reset", "windows_reset": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc := NewOpenAIQuotaService(repo, nil, tokenProvider, newQuotaRedirectingFactory(srv), nil)

	// 1. Start slow pre-reset query.
	preDone := make(chan *OpenAIQuotaUsage, 1)
	go func() {
		u, err := svc.QueryUsageWindows(ctx, 310)
		if err == nil {
			preDone <- u
		}
	}()
	<-preResetStarted

	// 2. Perform reset while pre-reset query is still in flight.
	res, err := svc.resetCredit(ctx, 310, "redeem-1", openAIManualResetSelection{})
	require.NoError(t, err)
	require.Equal(t, "reset", res.Code)

	// 3. Post-reset query must NOT join the pre-reset singleflight and must see 5%.
	postUsage, err := svc.QueryUsageWindows(ctx, 310)
	require.NoError(t, err)
	require.Equal(t, float64(5), postUsage.RateLimit.PrimaryWindow.UsedPercent)

	// 4. Now let the stale pre-reset query finish late. Because resetGen advanced
	// while it was in flight, QueryUsageWindows must retry under the new generation
	// and return the post-reset 5% (never returning stale 95%).
	close(releasePreReset)
	retriedUsage := <-preDone
	require.Equal(t, float64(5), retriedUsage.RateLimit.PrimaryWindow.UsedPercent)

	// 5. Subsequent cached read must STILL return post-reset 5%, never overwritten by stale 95%.
	afterUsage, err := svc.QueryUsageWindows(ctx, 310)
	require.NoError(t, err)
	require.Equal(t, float64(5), afterUsage.RateLimit.PrimaryWindow.UsedPercent)
	require.Equal(t, int32(2), usageCalls.Load())

	// 6. Even if a pre-reset OpenAIQuotaUsage somehow reached DB persistence after
	// a reset completed, IsResetGenerationCurrent / CachePostResetSnapshot /
	// CacheResetCreditsSnapshot must reject it so DB snapshots are never overwritten.
	staleSample := cloneOpenAIQuotaUsage(afterUsage)
	staleSample.resetGen = 0
	staleSample.windowsObservedAt = time.Now().UTC().Add(time.Minute)
	staleSample.RateLimitResetCredits = &OpenAIRateLimitResetCredits{AvailableCount: 99}
	require.False(t, svc.IsResetGenerationCurrent(staleSample))
	require.ErrorIs(t, svc.CachePostResetSnapshot(ctx, 310, staleSample), errOpenAIQuotaSnapshotRejected)
	require.ErrorIs(t, svc.CacheResetCreditsSnapshot(ctx, 310, staleSample), errOpenAIQuotaSnapshotRejected)

	// And OpenAIQuotaSnapshotRefreshService must skip persisting a superseded sample.
	parent := *account
	refreshRepo := &quotaSnapshotRefreshRepoStub{accounts: []Account{parent}}
	refreshSvc := NewOpenAIQuotaSnapshotRefreshService(refreshRepo, svc)
	// Inject a stale sample directly into cycleUsage to test refreshAccount's DB write guard.
	refreshSvc.cycleUsage = map[string]*OpenAIQuotaUsage{
		quotaSnapshotCycleKey(&parent): staleSample,
	}
	require.NoError(t, refreshSvc.refreshAccount(ctx, &parent))
	require.Empty(t, refreshRepo.wham, "superseded pre-reset sample must not write WHAM snapshot to DB")
	require.Empty(t, refreshRepo.reset, "superseded pre-reset sample must not write reset-credit snapshot to DB")
}

func TestCodexConformance_QuotaWindowsAndBackgroundCoalesceAndIsolateCallerCancel(t *testing.T) {
	ctx := context.Background()
	recentFetchedAt := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339Nano)
	futureExp := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)
	account := &Account{
		ID:       311,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-311",
			"chatgpt_user_id":    "member-311",
		},
		Extra: map[string]any{
			openaiQuotaResetCreditsKey: map[string]any{
				"available_count": 3,
				"credits":         []map[string]any{{"expires_at": futureExp}},
				"fetched_at":      recentFetchedAt,
			},
		},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{311: account}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-311"}}
	tokenProvider := NewOpenAITokenProvider(repo, tokenCache, nil)

	inFlight := make(chan struct{})
	release := make(chan struct{})
	var usageCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/backend-api/wham/usage" {
			if usageCalls.Add(1) == 1 {
				close(inFlight)
				<-release
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account_id": "workspace-311",
				"user_id":    "member-311",
				"rate_limit": map[string]any{
					"allowed":        true,
					"primary_window": map[string]any{"used_percent": 22, "limit_window_seconds": 18000, "reset_after_seconds": 3600},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	svc := NewOpenAIQuotaService(repo, nil, tokenProvider, newQuotaRedirectingFactory(srv), nil)

	ctx1, cancel1 := context.WithCancel(ctx)
	err1Ch := make(chan error, 1)
	go func() {
		_, err := svc.QueryUsageWindows(ctx1, 311)
		err1Ch <- err
	}()
	<-inFlight

	bgResCh := make(chan *OpenAIQuotaUsage, 1)
	bgErrCh := make(chan error, 1)
	go func() {
		u, err := svc.QueryUsageBackground(ctx, 311)
		bgResCh <- u
		bgErrCh <- err
	}()

	// Wait briefly for QueryUsageBackground to join the shared /wham/usage singleflight,
	// then cancel Caller 1 before releasing upstream.
	time.Sleep(40 * time.Millisecond)
	cancel1()
	require.ErrorIs(t, <-err1Ch, context.Canceled)

	close(release)
	require.NoError(t, <-bgErrCh, "caller 1 cancellation must not fail caller 2 sharing /wham/usage singleflight")
	bgUsage := <-bgResCh
	require.NotNil(t, bgUsage)
	require.Equal(t, float64(22), bgUsage.RateLimit.PrimaryWindow.UsedPercent)
	require.Equal(t, 3, bgUsage.RateLimitResetCredits.AvailableCount)
	require.Equal(t, int32(1), usageCalls.Load(), "QueryUsageWindows and QueryUsageBackground must share one /wham/usage call")
}

func TestQuotaBackgroundSharedReadsAreIsolatedByProxy(t *testing.T) {
	for _, blockedPath := range []string{"/backend-api/wham/usage", "/backend-api/wham/rate-limit-reset-credits"} {
		t.Run(blockedPath, func(t *testing.T) {
			oldProxy := &Proxy{ID: 10, Protocol: "http", Host: "old.test", Port: 8080, Username: "user", Password: "secret"}
			newProxy := &Proxy{ID: 20, Protocol: "http", Host: "new.test", Port: 8080}
			oldAccount := quotaSnapshotParent(1, StatusActive, true)
			oldAccount.Credentials["chatgpt_account_id"] = "workspace"
			oldAccount.Credentials["chatgpt_user_id"] = "member"
			oldAccount.ProxyID, oldAccount.Proxy = &oldProxy.ID, oldProxy
			newAccount := oldAccount
			newAccount.ID, newAccount.ProxyID, newAccount.Proxy = 2, &newProxy.ID, newProxy
			accounts := &stubQuotaAccountRepo{accounts: map[int64]*Account{1: &oldAccount, 2: &newAccount}}
			started, release := make(chan struct{}), make(chan struct{})
			releaseOld := sync.OnceFunc(func() { close(release) })
			var signalStarted sync.Once
			var newUsageCalls, newResetCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/backend-api/wham/usage":
					if r.Header.Get("X-Test-Egress") == "new" {
						newUsageCalls.Add(1)
					}
					_, _ = io.WriteString(w, `{"rate_limit":{"allowed":true},"rate_limit_reset_credits":{"available_count":1}}`)
				case "/backend-api/wham/rate-limit-reset-credits":
					if r.Header.Get("X-Test-Egress") == "new" {
						newResetCalls.Add(1)
					}
					_, _ = io.WriteString(w, `{"available_count":1,"credits":[]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			defer releaseOld()
			factory := newQuotaRedirectingFactory(server)
			reader := NewOpenAIQuotaService(accounts, nil, NewOpenAITokenProvider(accounts, nil, nil), func(proxyURL string) (*req.Client, error) {
				client, err := factory(proxyURL)
				if err != nil {
					return nil, err
				}
				return client.WrapRoundTripFunc(func(rt req.RoundTripper) req.RoundTripFunc {
					return func(r *req.Request) (*req.Response, error) {
						if proxyURL == oldProxy.URL() && r.URL.Path == blockedPath {
							signalStarted.Do(func() { close(started) })
							<-release
							return nil, &net.DNSError{Err: "no such host", Name: "old.test"}
						}
						if proxyURL == newProxy.URL() {
							r.SetHeader("X-Test-Egress", "new")
						}
						return rt.RoundTrip(r)
					}
				}), nil
			}, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			oldResult := make(chan string, 1)
			go func() {
				usage, err := reader.QueryUsageBackground(ctx, oldAccount.ID)
				kind := openAIHealthErrorKind(err)
				if err == nil && usage.Warning != nil {
					kind = usage.Warning.Kind
				}
				oldResult <- kind
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("old proxy request did not enter the target endpoint")
			}
			usage, err := reader.QueryUsageBackground(ctx, newAccount.ID)
			require.NoError(t, err)
			require.Nil(t, usage.Warning)
			require.EqualValues(t, 1, newUsageCalls.Load())
			require.EqualValues(t, 1, newResetCalls.Load())
			releaseOld()
			select {
			case kind := <-oldResult:
				require.Equal(t, "network_error", kind)
			case <-ctx.Done():
				t.Fatal("old proxy request did not finish")
			}
		})
	}
}

func TestCodexConformance_QuotaResetCreditReuseRespectsChangedCountAndExpiry(t *testing.T) {
	ctx := context.Background()
	recentFetchedAt := time.Now().UTC().Add(-1 * time.Minute).Format(time.RFC3339Nano)
	futureExp := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	pastExp := time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339)

	var usageCount atomic.Int32
	var creditCalls atomic.Int32
	var liveAvailableCount atomic.Int32
	liveAvailableCount.Store(2) // Differs from cached 3!

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			usageCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account_id":               "workspace-312",
				"user_id":                  "member-312",
				"rate_limit":               map[string]any{"allowed": true},
				"rate_limit_reset_credits": map[string]any{"available_count": liveAvailableCount.Load()},
			})
		case "/backend-api/wham/rate-limit-reset-credits":
			creditCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available_count": liveAvailableCount.Load(),
				"credits":         []map[string]any{{"expires_at": futureExp}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Case 1: /wham/usage reports changed available_count (2 vs cached 3) -> MUST NOT reuse stale 3.
	account := &Account{
		ID:       312,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-312",
			"chatgpt_user_id":    "member-312",
		},
		Extra: map[string]any{
			openaiQuotaResetCreditsKey: map[string]any{
				"available_count": 3,
				"credits":         []map[string]any{{"expires_at": futureExp}},
				"fetched_at":      recentFetchedAt,
			},
		},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{312: account}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-312-a"}}
	svc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokenCache, nil), newQuotaRedirectingFactory(srv), nil)

	u1, err := svc.QueryUsageBackground(ctx, 312)
	require.NoError(t, err)
	require.False(t, u1.resetCreditsReused, "changed available_count from /wham/usage must bypass cached reset-credit reuse")
	require.Equal(t, 2, u1.RateLimitResetCredits.AvailableCount)
	require.Equal(t, int32(1), creditCalls.Load())

	// Case 2: Cached snapshot has an expired credit -> MUST NOT reuse even if count matches.
	account.Extra[openaiQuotaResetCreditsKey] = map[string]any{
		"available_count": 2,
		"credits":         []map[string]any{{"expires_at": pastExp}},
		"fetched_at":      recentFetchedAt,
	}
	tokenCache.tokens[OpenAITokenCacheKey(account)] = "tok-312-b" // rotate token to bypass 15s cache
	u2, err := svc.QueryUsageBackground(ctx, 312)
	require.NoError(t, err)
	require.False(t, u2.resetCreditsReused, "expired credit in cached snapshot must trigger fresh fetch")
	require.Equal(t, int32(2), creditCalls.Load())

	// Case 3: Token rotation replaces single per-member cache entry without leaking keys or queryIdentity.
	for i := 0; i < 5; i++ {
		tokenCache.tokens[OpenAITokenCacheKey(account)] = "tok-312-rot-" + uuid.NewString()
		_, err := svc.QueryUsageWindows(ctx, 312)
		require.NoError(t, err)
	}
	svc.usageCacheMu.Lock()
	require.Len(t, svc.windowsCache, 1, "token rotation must overwrite per-member cache entry without unbounded growth")
	for _, entry := range svc.windowsCache {
		require.Nil(t, entry.usage.queryIdentity, "cached usage must not retain Account snapshot")
	}
	svc.usageCacheMu.Unlock()
}

func TestCodexConformance_ShadowRefreshPreservesOriginalResetCreditFetchedAtOnReuse(t *testing.T) {
	originalObservedAt := time.Date(2026, 8, 25, 9, 55, 0, 0, time.UTC)
	originalFetchedAt := formatCodexWhamSnapshotGeneration(originalObservedAt)
	now := time.Date(2026, 8, 25, 10, 0, 0, 0, time.UTC)

	parent := quotaSnapshotParent(20, StatusActive, true)
	parentID := parent.ID
	shadow := &Account{
		ID:              21,
		Platform:        PlatformOpenAI,
		Type:            AccountTypeOAuth,
		ParentAccountID: &parentID,
		QuotaDimension:  QuotaDimensionSpark,
	}
	repo := &quotaSnapshotRefreshRepoStub{
		accounts: []Account{parent},
		shadows:  map[int64][]*Account{parent.ID: {shadow}},
		reset: map[int64]*OpenAIResetCreditSnapshot{
			parent.ID: {AvailableCount: 2, FetchedAt: originalFetchedAt},
			shadow.ID: {AvailableCount: 2, FetchedAt: originalFetchedAt},
		},
	}
	usage := quotaSnapshotTestUsage()
	usage.resetCreditsReused = true
	usage.resetCreditsObservedAt = originalObservedAt
	usage.RateLimitResetCredits = &OpenAIRateLimitResetCredits{AvailableCount: 2}

	svc := NewOpenAIQuotaSnapshotRefreshService(repo, &quotaSnapshotUsageReaderStub{usage: usage})
	svc.now = func() time.Time { return now }

	require.NoError(t, svc.RunOnce(context.Background()))
	require.Equal(t, originalFetchedAt, repo.reset[parent.ID].FetchedAt, "reused reset-credit snapshot must not bump parent fetched_at")
	require.Equal(t, originalFetchedAt, repo.reset[shadow.ID].FetchedAt, "reused reset-credit snapshot must not bump shadow fetched_at")
}

func TestCodexConformance_UnscopedRefreshTokenAssignsEphemeralScope(t *testing.T) {
	var seenScopes []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	origCheck := chatGPTAccountsCheckURL
	origSub := chatGPTSubscriptionsURL
	chatGPTAccountsCheckURL = srv.URL + "/accounts/check"
	chatGPTSubscriptionsURL = srv.URL + "/subscriptions"
	defer func() {
		chatGPTAccountsCheckURL = origCheck
		chatGPTSubscriptionsURL = origSub
	}()

	oauthClient := &scopeCapturingOAuthClient{
		tokenResp: &openai.TokenResponse{
			AccessToken:  "access-ephemeral",
			RefreshToken: "refresh-ephemeral",
			ExpiresIn:    3600,
		},
	}
	oauthSvc := NewOpenAIOAuthService(nil, oauthClient)
	oauthSvc.SetScopedPrivacyClientFactory(func(scope, proxyURL string) (*req.Client, error) {
		mu.Lock()
		seenScopes = append(seenScopes, scope)
		mu.Unlock()
		return newQuotaRedirectingFactory(srv)(proxyURL)
	})

	_, err := oauthSvc.RefreshTokenWithClientID(context.Background(), "rt-1", "", "")
	require.NoError(t, err)
	firstScope := oauthClient.lastRefreshScope
	require.True(t, strings.HasPrefix(firstScope, "ephemeral:"), "unscoped refresh must mint ephemeral scope, got %q", firstScope)

	_, err = oauthSvc.RefreshTokenWithClientID(context.Background(), "rt-2", "", "")
	require.NoError(t, err)
	secondScope := oauthClient.lastRefreshScope
	require.True(t, strings.HasPrefix(secondScope, "ephemeral:"))
	require.NotEqual(t, firstScope, secondScope, "independent unscoped refreshes must not share a scope")
	mu.Lock()
	require.Contains(t, seenScopes, firstScope)
	require.Contains(t, seenScopes, secondScope)
	mu.Unlock()
}

func TestCodexConformance_PlanChangeSubscriptionFailureClearsOldExpiryAndRespectsBackoff(t *testing.T) {
	var subCalls atomic.Int32
	var failLookup atomic.Bool
	failLookup.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failLookup.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"temporary"}`))
			return
		}
		if strings.Contains(r.URL.Path, "subscriptions") {
			subCalls.Add(1)
			_, _ = w.Write([]byte(`{"plan_type":"pro","active_until":"2028-01-01T00:00:00Z"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	origCheck := chatGPTAccountsCheckURL
	origSub := chatGPTSubscriptionsURL
	chatGPTAccountsCheckURL = srv.URL + "/accounts/check"
	chatGPTSubscriptionsURL = srv.URL + "/subscriptions"
	defer func() {
		chatGPTAccountsCheckURL = origCheck
		chatGPTSubscriptionsURL = origSub
	}()

	idToken := makeConformanceTestJWT(t, map[string]any{
		"email": "plan-fail@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "ws-plan-fail",
			"chatgpt_user_id":    "user-plan-fail",
			"chatgpt_plan_type":  "pro",
		},
	})
	oauthSvc := NewOpenAIOAuthService(nil, &scopeCapturingOAuthClient{
		tokenResp: &openai.TokenResponse{
			AccessToken:  "fresh-access",
			RefreshToken: "fresh-refresh",
			IDToken:      idToken,
			ExpiresIn:    3600,
		},
	})
	oauthSvc.SetScopedPrivacyClientFactory(func(_, proxyURL string) (*req.Client, error) {
		return newQuotaRedirectingFactory(srv)(proxyURL)
	})
	refresher := NewOpenAITokenRefresher(oauthSvc, nil)

	oldPlusExpiry := time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339)
	account := &Account{
		ID:       902,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"refresh_token":           "old-refresh",
			"chatgpt_account_id":      "ws-plan-fail",
			"plan_type":               "plus",
			"subscription_expires_at": oldPlusExpiry,
		},
		Extra: map[string]any{
			"privacy_mode": PrivacyModeTrainingOff,
		},
	}

	// 1. Plan changes plus -> pro, subscription lookup fails: old Plus expiry must be cleared!
	merged1, err := refresher.Refresh(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, "pro", merged1["plan_type"])
	require.NotContains(t, merged1, "subscription_expires_at", "failed subscription re-query after plan change must clear stale expiry instead of pairing it with new plan")

	// 2. A normal token refresh before the scheduled check keeps the backoff.
	account.Credentials = merged1
	failLookup.Store(false)
	merged2, err := refresher.Refresh(context.Background(), account)
	require.NoError(t, err)
	require.Zero(t, subCalls.Load())
	require.NotContains(t, merged2, "subscription_expires_at")
	require.Equal(t, merged1["subscription_next_check_at"], merged2["subscription_next_check_at"])
	require.Equal(t, OpenAISubscriptionCheckStatusFailed, merged2["subscription_check_status"])

	// 3. Once due, the next refresh re-queries and stores the recovered expiry.
	account.Credentials = merged2
	account.Credentials["subscription_next_check_at"] = time.Now().Add(-time.Second).UTC().Format(time.RFC3339)
	merged3, err := refresher.Refresh(t.Context(), account)
	require.NoError(t, err)
	require.EqualValues(t, 1, subCalls.Load())
	require.Equal(t, "2028-01-01T00:00:00Z", merged3["subscription_expires_at"])
}

func TestCodexConformance_ShortCreditsCacheValidatesCountAndExpiryWithoutTokenRotation(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	shortExp := now.Add(30 * time.Millisecond).Format(time.RFC3339Nano)
	futureExp := now.Add(24 * time.Hour).Format(time.RFC3339)

	var liveCount atomic.Int32
	liveCount.Store(3)
	var creditCalls atomic.Int32
	var returnShortExp atomic.Bool
	returnShortExp.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account_id":               "workspace-315",
				"user_id":                  "member-315",
				"rate_limit":               map[string]any{"allowed": true},
				"rate_limit_reset_credits": map[string]any{"available_count": liveCount.Load()},
			})
		case "/backend-api/wham/rate-limit-reset-credits":
			creditCalls.Add(1)
			exp := futureExp
			if returnShortExp.Load() {
				exp = shortExp
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available_count": liveCount.Load(),
				"credits":         []map[string]any{{"expires_at": exp}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	account := &Account{
		ID:       315,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-315",
			"chatgpt_user_id":    "member-315",
		},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{315: account}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-315-fixed"}}
	svc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokenCache, nil), newQuotaRedirectingFactory(srv), nil)

	// 1. Initial background query populates both windowsCache and creditsCache (count=3, shortExp).
	u1, err := svc.QueryUsageBackground(ctx, 315)
	require.NoError(t, err)
	require.Equal(t, 3, u1.RateLimitResetCredits.AvailableCount)
	require.Equal(t, int32(1), creditCalls.Load())

	// 2. Expire ONLY windowsCache (leaving creditsCache fresh <15s) and change live count to 2.
	liveCount.Store(2)
	returnShortExp.Store(false)
	member := weeklyQuotaIdentity(account, "workspace-315")
	svc.usageCacheMu.Lock()
	delete(svc.windowsCache, member)
	svc.usageCacheMu.Unlock()

	u2, err := svc.QueryUsageBackground(ctx, 315)
	require.NoError(t, err)
	require.Equal(t, 2, u2.RateLimitResetCredits.AvailableCount, "15s creditsCache must not override a newer /wham/usage count")
	require.Equal(t, int32(2), creditCalls.Load())

	// 3. Re-seed creditsCache with an already-expired credit (while fetchedAt is still <15s)
	// and verify loadCachedResetCreditDetails invalidates it and fetches fresh details.
	time.Sleep(45 * time.Millisecond)
	svc.usageCacheMu.Lock()
	entry := svc.creditsCache[member]
	entry.details.Credits = []OpenAIRateLimitResetCreditDetail{{ExpiresAt: shortExp}}
	svc.creditsCache[member] = entry
	delete(svc.windowsCache, member)
	svc.usageCacheMu.Unlock()

	u3, err := svc.QueryUsageBackground(ctx, 315)
	require.NoError(t, err)
	require.Equal(t, int32(3), creditCalls.Load(), "expired credit inside 15s creditsCache must trigger fresh detail fetch")
	require.Equal(t, futureExp, u3.RateLimitResetCredits.Credits[0].ExpiresAt)
}

func TestCodexConformance_FailedResetCreditDetailDoesNotSuppressNextCycleRetry(t *testing.T) {
	ctx := context.Background()
	futureExp := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)

	var failDetails atomic.Bool
	failDetails.Store(true)
	var creditCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account_id":               "workspace-316",
				"user_id":                  "member-316",
				"rate_limit":               map[string]any{"allowed": true},
				"rate_limit_reset_credits": map[string]any{"available_count": 2},
			})
		case "/backend-api/wham/rate-limit-reset-credits":
			creditCalls.Add(1)
			if failDetails.Load() {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available_count": 2,
				"credits":         []map[string]any{{"expires_at": futureExp}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	account := &Account{
		ID:       316,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-316",
			"chatgpt_user_id":    "member-316",
		},
		Extra: map[string]any{},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{316: account}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-316"}}
	svc := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, tokenCache, nil), newQuotaRedirectingFactory(srv), nil)

	// 1. Details endpoint fails -> count-only fallback marked incomplete with windowsObservedAt.
	u1, err := svc.QueryUsageBackground(ctx, 316)
	require.NoError(t, err)
	require.NotNil(t, u1.Warning)
	require.True(t, u1.resetCreditsIncomplete)
	require.Equal(t, u1.windowsObservedAt, u1.resetCreditsObservedAt)
	require.NoError(t, svc.CacheResetCreditsSnapshot(ctx, 316, u1))

	persisted, ok := repo.extraUpdates[316][openaiQuotaResetCreditsKey].(*OpenAIResetCreditSnapshot)
	require.True(t, ok)
	require.True(t, persisted.Incomplete)
	require.Equal(t, formatCodexWhamSnapshotGeneration(u1.windowsObservedAt), persisted.FetchedAt)

	// Simulate persisted incomplete snapshot loaded back into account.Extra on next cycle.
	account.Extra[openaiQuotaResetCreditsKey] = persisted
	failDetails.Store(false)
	callsBeforeCycle2 := creditCalls.Load()
	require.GreaterOrEqual(t, callsBeforeCycle2, int32(1))
	member := weeklyQuotaIdentity(account, "workspace-316")
	svc.usageCacheMu.Lock()
	delete(svc.windowsCache, member)
	svc.usageCacheMu.Unlock()

	// 2. Next cycle MUST NOT reuse the incomplete snapshot and MUST retry /rate-limit-reset-credits.
	u2, err := svc.QueryUsageBackground(ctx, 316)
	require.NoError(t, err)
	require.Nil(t, u2.Warning)
	require.False(t, u2.resetCreditsIncomplete)
	require.False(t, u2.resetCreditsReused)
	require.Len(t, u2.RateLimitResetCredits.Credits, 1)
	require.Equal(t, futureExp, u2.RateLimitResetCredits.Credits[0].ExpiresAt)
	require.Equal(t, callsBeforeCycle2+1, creditCalls.Load())
}

func TestCodexConformance_WSFingerprintPreservesWindowGenerationAndBreaksContextChain(t *testing.T) {
	for _, mode := range []codexFingerprintMode{codexFingerprintSession, codexFingerprintFull} {
		t.Run(string(mode), func(t *testing.T) {
			account := newTestOAuthAccount(4540, map[string]any{
				codexFingerprintModeExtraKey: string(mode),
			})
			clientHeaders := http.Header{}
			clientHeaders.Set("session-id", "client-ws-win")

			fpTurn1 := resolveCodexFingerprintIDsFromRequest(account, clientHeaders)
			require.NotNil(t, fpTurn1)

			// Turn 1: client window "client-thread:0"
			rawTurn1 := []byte(`{"type":"response.create","model":"gpt-5.6-codex","client_metadata":{"x-codex-window-id":"client-thread:0","x-codex-turn-metadata":"{\"window_id\":\"client-thread:0\"}"}}`)
			outTurn1, changed1, err := applyCodexFingerprintClientMetadataRaw(rawTurn1, fpTurn1)
			require.NoError(t, err)
			require.True(t, changed1)
			require.Equal(t, fpTurn1.threadID+":0", gjson.GetBytes(outTurn1, "client_metadata.x-codex-window-id").String())

			win1 := openAIWSPayloadCodexWindowID(rawTurn1)
			_, boundary1, err := normalizeOpenAIWSContextWindowBoundaryWithWindowID(outTurn1, win1, "")
			require.NoError(t, err)
			require.False(t, boundary1.Changed)
			require.Equal(t, "client-thread:0", boundary1.WindowID)

			// Turn 2: client moves to new context window "client-thread:1" while still carrying previous_response_id.
			rawTurn2 := []byte(`{"type":"response.create","model":"gpt-5.6-codex","previous_response_id":"resp_old_window","client_metadata":{"x-codex-window-id":"client-thread:1","x-codex-turn-metadata":"{\"window_id\":\"client-thread:1\"}"}}`)
			fpTurn2 := fpTurn1.forNextTurn(time.Now())
			outTurn2, changed2, err := applyCodexFingerprintClientMetadataRaw(rawTurn2, fpTurn2)
			require.NoError(t, err)
			require.True(t, changed2)
			require.Equal(t, fpTurn2.threadID+":1", gjson.GetBytes(outTurn2, "client_metadata.x-codex-window-id").String(), "outbound window_id must preserve window generation suffix")

			win2 := openAIWSPayloadCodexWindowID(rawTurn2)
			brokenPayload, boundary2, err := normalizeOpenAIWSContextWindowBoundaryWithWindowID(outTurn2, win2, boundary1.WindowID)
			require.NoError(t, err)
			require.True(t, boundary2.Changed, "window rollover must trigger context boundary change")
			require.True(t, boundary2.PreviousResponseIDRemoved, "previous_response_id must be dropped on window rollover")
			require.False(t, gjson.GetBytes(brokenPayload, "previous_response_id").Exists())
		})
	}
}

func TestCodexConformance_ResetGenerationGuardWorksWithoutChatGPTUserID(t *testing.T) {
	ctx := context.Background()
	account := &Account{
		ID:       317,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Status:   StatusActive,
		Credentials: map[string]any{
			"chatgpt_account_id": "workspace-no-user-id",
		},
	}
	repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{317: account}}
	tokenCache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(account): "tok-317"}}
	tokenProvider := NewOpenAITokenProvider(repo, tokenCache, nil)

	preStarted := make(chan struct{})
	releasePre := make(chan struct{})
	var usageCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/backend-api/wham/usage":
			if usageCalls.Add(1) == 1 {
				close(preStarted)
				<-releasePre
				_ = json.NewEncoder(w).Encode(map[string]any{
					"account_id": "workspace-no-user-id",
					"rate_limit": map[string]any{
						"allowed":        true,
						"primary_window": map[string]any{"used_percent": 95, "limit_window_seconds": 18000, "reset_after_seconds": 3600},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account_id": "workspace-no-user-id",
				"rate_limit": map[string]any{
					"allowed":        true,
					"primary_window": map[string]any{"used_percent": 5, "limit_window_seconds": 18000, "reset_after_seconds": 18000},
				},
			})
		case "/backend-api/wham/rate-limit-reset-credits/consume":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "reset", "windows_reset": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	svc := NewOpenAIQuotaService(repo, nil, tokenProvider, newQuotaRedirectingFactory(srv), nil)

	preDone := make(chan *OpenAIQuotaUsage, 1)
	go func() {
		u, err := svc.QueryUsageWindows(ctx, 317)
		if err == nil {
			preDone <- u
		}
	}()
	<-preStarted

	res, err := svc.resetCredit(ctx, 317, "redeem-no-user-id", openAIManualResetSelection{})
	require.NoError(t, err)
	require.Equal(t, "reset", res.Code)

	postUsage, err := svc.QueryUsageWindows(ctx, 317)
	require.NoError(t, err)
	require.Equal(t, float64(5), postUsage.RateLimit.PrimaryWindow.UsedPercent)

	close(releasePre)
	retriedUsage := <-preDone
	require.Equal(t, float64(5), retriedUsage.RateLimit.PrimaryWindow.UsedPercent, "missing chatgpt_user_id must still guard in-flight pre-reset sample via acct:<id>")
	require.Equal(t, int32(2), usageCalls.Load())

	stale := cloneOpenAIQuotaUsage(postUsage)
	stale.resetGen = 0
	require.False(t, svc.IsResetGenerationCurrent(stale))
}

func TestCodexConformance_OffModePreservesClientRequestIDEqualsThreadID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := &Account{
		ID:       4550,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"chatgpt_account_id": "chatgpt-acc-4550",
			"chatgpt_user_id":    "chatgpt-user-4550",
		},
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set("api_key", &APIKey{ID: 88})
	c.Request.Header.Set("thread-id", "raw-thread-uuid")
	c.Request.Header.Set("x-client-request-id", "raw-thread-uuid")

	svc := &OpenAIGatewayService{}
	req, err := svc.buildUpstreamRequest(
		context.Background(), c, account,
		[]byte(`{"model":"gpt-5.6-codex","stream":true}`),
		"oauth-token", true, "", true,
	)
	require.NoError(t, err)
	require.NotEmpty(t, req.Header.Get("thread-id"))
	require.NotEqual(t, "raw-thread-uuid", req.Header.Get("thread-id"))
	require.Equal(t, req.Header.Get("thread-id"), req.Header.Get("x-client-request-id"), "off/device mode must preserve official x-client-request-id == thread-id")

	wsHeaders, _, err := svc.buildOpenAIWSHeaders(
		context.Background(), c, account, "oauth-token",
		OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2},
		true, "", "", "", "gpt-5.6-codex", "",
	)
	require.NoError(t, err)
	require.Equal(t, wsHeaders.Get("thread-id"), wsHeaders.Get("x-client-request-id"))
	require.Equal(t, req.Header.Get("thread-id"), wsHeaders.Get("thread-id"))
}

func TestCodexConformance_ModelsVersionHeaderAlignedWithCanonicalUA(t *testing.T) {
	var gotVersion, gotUA, gotClientVersion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.Header.Get("Version")
		gotUA = r.Header.Get("User-Agent")
		gotClientVersion = r.URL.Query().Get("client_version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-5.6-codex","display_name":"GPT-5.6 Codex"}]}`))
	}))
	defer srv.Close()

	origURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = srv.URL
	defer func() { chatgptCodexModelsURL = origURL }()

	s := &OpenAIGatewayService{}
	_, err := s.FetchCodexModelsManifest(context.Background(), newCodexModelsTestAccount(), "0.171.0", "")
	require.NoError(t, err)
	require.Equal(t, "0.171.0", gotClientVersion, "client_version query param must still pass through")
	require.Equal(t, CodexCanonicalClientVersion(), gotVersion, "Version header must align with canonical User-Agent version")
	require.Contains(t, gotUA, "/"+gotVersion+" ")
}

func TestCodexConformance_WebEnrichedPlanChangeClearsOldExpiryOnFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "accounts/check") {
			// accounts/check discovers plan upgraded to pro without returning expires_at.
			_, _ = w.Write([]byte(`{"accounts":{"ws-web-plan":{"account":{"account_id":"ws-web-plan","plan_type":"pro"}}}}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"subscription lookup down"}`))
	}))
	defer srv.Close()

	origCheck := chatGPTAccountsCheckURL
	origSub := chatGPTSubscriptionsURL
	chatGPTAccountsCheckURL = srv.URL + "/accounts/check"
	chatGPTSubscriptionsURL = srv.URL + "/subscriptions"
	defer func() {
		chatGPTAccountsCheckURL = origCheck
		chatGPTSubscriptionsURL = origSub
	}()

	oauthSvc := NewOpenAIOAuthService(nil, &scopeCapturingOAuthClient{
		tokenResp: &openai.TokenResponse{
			AccessToken:  "fresh-access",
			RefreshToken: "fresh-refresh",
			ExpiresIn:    3600,
		},
	})
	oauthSvc.SetScopedPrivacyClientFactory(func(_, proxyURL string) (*req.Client, error) {
		return newQuotaRedirectingFactory(srv)(proxyURL)
	})
	refresher := NewOpenAITokenRefresher(oauthSvc, nil)

	expiredPlus := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	account := &Account{
		ID:       903,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"refresh_token":           "old-refresh",
			"chatgpt_account_id":      "ws-web-plan",
			"plan_type":               "plus",
			"subscription_expires_at": expiredPlus,
		},
		Extra: map[string]any{
			"privacy_mode": PrivacyModeTrainingOff,
		},
	}

	merged, err := refresher.Refresh(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, "pro", merged["plan_type"])
	require.NotContains(t, merged, "subscription_expires_at", "web-enriched plan change with failed subscription lookup must clear old expiry")
}
