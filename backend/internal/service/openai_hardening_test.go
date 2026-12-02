//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/servertiming"
	"github.com/gin-gonic/gin"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestOpenAIWSConnPool_DoesNotReuseAcrossProxyURLOrAuthOwnerChange(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
	cfg.Gateway.OpenAIWS.MinIdlePerAccount = 0
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1

	pool := newOpenAIWSConnPool(cfg)
	dialer := &openAIWSCountingDialer{}
	pool.setClientDialerForTest(dialer)

	baseAccount := &Account{
		ID:       301,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-alpha",
			"chatgpt_user_id":    "user-alpha",
			"email":              "alpha@example.com",
		},
	}
	baseHeaders := http.Header{
		"Authorization":      []string{"Bearer " + makeTestOpenAIJWTForHardening("sub-alpha", "user-alpha", "acct-alpha", "sig-1")},
		"Chatgpt-Account-Id": []string{"acct-alpha"},
	}

	first, err := pool.Acquire(context.Background(), openAIWSAcquireRequest{
		Account:  baseAccount,
		WSURL:    "wss://chatgpt.com/backend-api/codex/responses",
		ProxyURL: "http://127.0.0.1:8080",
		Headers:  baseHeaders,
	})
	require.NoError(t, err)
	firstID := first.ConnID()
	first.Release()
	require.Equal(t, 1, dialer.DialCount())

	// Identical credential + stable owner reuses the pooled connection across turns.
	sameCredHeaders := http.Header{
		"Authorization":      []string{"Bearer " + makeTestOpenAIJWTForHardening("sub-alpha", "user-alpha", "acct-alpha", "sig-1")},
		"Chatgpt-Account-Id": []string{"acct-alpha"},
	}
	reused, err := pool.Acquire(context.Background(), openAIWSAcquireRequest{
		Account:  baseAccount,
		WSURL:    "wss://chatgpt.com/backend-api/codex/responses",
		ProxyURL: "http://127.0.0.1:8080",
		Headers:  sameCredHeaders,
	})
	require.NoError(t, err)
	require.True(t, reused.Reused())
	require.Equal(t, firstID, reused.ConnID())
	reused.Release()
	require.Equal(t, 1, dialer.DialCount())

	// Changing Bearer credential (even with same JWT claims) must NOT reuse a prior WS
	// connection so upstream always authenticates the new token at handshake time.
	rotatedHeaders := http.Header{
		"Authorization":      []string{"Bearer " + makeTestOpenAIJWTForHardening("sub-alpha", "user-alpha", "acct-alpha", "sig-2")},
		"Chatgpt-Account-Id": []string{"acct-alpha"},
	}
	rotatedLease, err := pool.Acquire(context.Background(), openAIWSAcquireRequest{
		Account:  baseAccount,
		WSURL:    "wss://chatgpt.com/backend-api/codex/responses",
		ProxyURL: "http://127.0.0.1:8080",
		Headers:  rotatedHeaders,
	})
	require.NoError(t, err)
	require.False(t, rotatedLease.Reused())
	require.NotEqual(t, firstID, rotatedLease.ConnID())
	rotatedLease.Release()
	require.Equal(t, 2, dialer.DialCount())

	// Switching proxy URL must NOT reuse the old connection.
	newProxyLease, err := pool.Acquire(context.Background(), openAIWSAcquireRequest{
		Account:  baseAccount,
		WSURL:    "wss://chatgpt.com/backend-api/codex/responses",
		ProxyURL: "http://127.0.0.1:9090",
		Headers:  rotatedHeaders,
	})
	require.NoError(t, err)
	require.False(t, newProxyLease.Reused())
	require.NotEqual(t, firstID, newProxyLease.ConnID())
	proxyConnID := newProxyLease.ConnID()
	newProxyLease.Release()
	require.Equal(t, 3, dialer.DialCount())

	// Switching upstream WS URL must NOT reuse the old connection.
	newURLLease, err := pool.Acquire(context.Background(), openAIWSAcquireRequest{
		Account:  baseAccount,
		WSURL:    "wss://api.openai.com/v1/responses",
		ProxyURL: "http://127.0.0.1:9090",
		Headers:  rotatedHeaders,
	})
	require.NoError(t, err)
	require.False(t, newURLLease.Reused())
	require.NotEqual(t, proxyConnID, newURLLease.ConnID())
	urlConnID := newURLLease.ConnID()
	newURLLease.Release()
	require.Equal(t, 4, dialer.DialCount())

	// Re-authorizing the same local account ID to a different OpenAI owner must NOT reuse.
	reauthedAccount := &Account{
		ID:       301,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"chatgpt_account_id": "acct-beta",
			"chatgpt_user_id":    "user-beta",
			"email":              "beta@example.com",
		},
	}
	reauthedHeaders := http.Header{
		"Authorization":      []string{"Bearer token-beta"},
		"Chatgpt-Account-Id": []string{"acct-beta"},
	}
	reauthedLease, err := pool.Acquire(context.Background(), openAIWSAcquireRequest{
		Account:  reauthedAccount,
		WSURL:    "wss://api.openai.com/v1/responses",
		ProxyURL: "http://127.0.0.1:9090",
		Headers:  reauthedHeaders,
	})
	require.NoError(t, err)
	require.False(t, reauthedLease.Reused())
	require.NotEqual(t, urlConnID, reauthedLease.ConnID())
	reauthedLease.Release()
	require.Equal(t, 5, dialer.DialCount())
}

func TestCoderOpenAIWSClientDialer_DirectClientsIsolatedPerAccountAndIgnoreEnvProxy(t *testing.T) {
	dialer := newDefaultOpenAIWSClientDialer()
	impl, ok := dialer.(*coderOpenAIWSClientDialer)
	require.True(t, ok)

	c1, err := impl.httpClientForAccount("", "acct:10")
	require.NoError(t, err)
	c1Again, err := impl.httpClientForAccount("", "acct:10")
	require.NoError(t, err)
	require.Same(t, c1, c1Again)

	c2, err := impl.httpClientForAccount("", "acct:20")
	require.NoError(t, err)
	require.NotSame(t, c1, c2, "direct WS HTTP clients must be isolated per account")

	t1, ok := c1.Transport.(*http.Transport)
	require.True(t, ok)
	require.Nil(t, t1.Proxy, "direct WS transport must not inherit environment proxy")
}

func TestOpenAICodexPATWhoamiRefusesRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	origURL := openAICodexPATWhoamiURL
	openAICodexPATWhoamiURL = redirector.URL
	defer func() { openAICodexPATWhoamiURL = origURL }()

	svc := NewOpenAIOAuthService(nil, nil)
	defer svc.Stop()

	_, err := svc.ValidateCodexPersonalAccessToken(context.Background(), "at-test-redirect", "")
	require.Error(t, err)
	require.Zero(t, targetHits.Load(), "PAT whoami must not follow HTTP redirects")
}

func TestOpenAIReferralCallSetsAccountScopeAndOmitsCodexCLIHeaders(t *testing.T) {
	client := &referralClientStub{eligibility: &OpenAIReferralEligibility{ShouldShow: false}}
	svc, _ := referralTestService(t, "plus", client)

	_, err := svc.QueryReferralEligibility(context.Background(), 100)
	require.NoError(t, err)
	require.Len(t, client.calls, 1)
	require.Equal(t, "acct:100", client.calls[0].Scope)
	hdrs := make(http.Header)
	for k, v := range client.calls[0].Headers {
		hdrs.Set(k, v)
	}
	require.Empty(t, hdrs.Get("User-Agent"))
	require.Empty(t, hdrs.Get("Originator"))
	require.Empty(t, hdrs.Get("Version"))
	require.Equal(t, "Bearer test-token", hdrs.Get("Authorization"))
	require.Equal(t, "workspace-test", hdrs.Get("ChatGPT-Account-ID"))
}

type failingProxyRepoStub struct {
	ProxyRepository
	err error
}

func (r *failingProxyRepoStub) GetByID(context.Context, int64) (*Proxy, error) {
	return nil, r.err
}

func TestResolveStrictAccountProxyURL_RefusesSilentDowngrade(t *testing.T) {
	proxyID := int64(99)
	account := &Account{
		ID:       501,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		ProxyID:  &proxyID,
		Credentials: map[string]any{
			"access_token":  "at-token",
			"refresh_token": "rt-token",
		},
	}

	// Proxy lookup failure must fail closed without touching upstream OAuth client.
	oauthClient := &openaiOAuthClientRefreshStub{
		result: &openai.TokenResponse{AccessToken: "rotated", RefreshToken: "rotated-rt", ExpiresIn: 3600},
	}
	svc := NewOpenAIOAuthService(&failingProxyRepoStub{err: errors.New("db timeout")}, oauthClient)
	defer svc.Stop()

	_, err := svc.RefreshAccountToken(context.Background(), account)
	require.Error(t, err)
	require.Equal(t, "ACCOUNT_PROXY_UNAVAILABLE", infraerrors.Reason(err))
	require.Zero(t, atomic.LoadInt32(&oauthClient.refreshCalls), "must not call upstream when bound proxy lookup fails")
	require.False(t, isNonRetryableRefreshError(err), "proxy lookup failure must not be misclassified as credential failure")
}

func TestOpenAIPrivacySkipsPATAndAgentIdentity(t *testing.T) {
	var factoryCalls atomic.Int32
	factory := func(string) (*req.Client, error) {
		factoryCalls.Add(1)
		return nil, errors.New("must not be called")
	}

	adminSvc := &adminServiceImpl{privacyClientFactory: factory}
	refreshSvc := &TokenRefreshService{privacyClientFactory: factory}

	patAccount := &Account{
		ID:       21,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token": "at-personal-access-token",
			"auth_mode":    OpenAIAuthModePersonalAccessToken,
		},
	}
	agentAccount := &Account{
		ID:       22,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token": "agent-token",
			"auth_mode":    OpenAIAuthModeAgentIdentity,
		},
	}

	require.Empty(t, adminSvc.EnsureOpenAIPrivacy(context.Background(), patAccount))
	require.Empty(t, adminSvc.ForceOpenAIPrivacy(context.Background(), patAccount))
	require.Empty(t, adminSvc.EnsureOpenAIPrivacy(context.Background(), agentAccount))
	require.Empty(t, adminSvc.ForceOpenAIPrivacy(context.Background(), agentAccount))
	refreshSvc.ensureOpenAIPrivacy(context.Background(), patAccount)
	refreshSvc.ensureOpenAIPrivacy(context.Background(), agentAccount)
	require.Zero(t, factoryCalls.Load())
}

type blockingOpenAIOAuthClient struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (c *blockingOpenAIOAuthClient) ExchangeCode(context.Context, string, string, string, string, string) (*openai.TokenResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *blockingOpenAIOAuthClient) RefreshToken(context.Context, string, string) (*openai.TokenResponse, error) {
	return nil, errors.New("not implemented")
}

func (c *blockingOpenAIOAuthClient) RefreshTokenWithClientID(_ context.Context, refreshToken, _, _ string) (*openai.TokenResponse, error) {
	n := c.calls.Add(1)
	if n == 1 {
		close(c.started)
		<-c.release
	}
	return &openai.TokenResponse{
		AccessToken:  "rotated-access",
		RefreshToken: "rotated-refresh-from-" + refreshToken,
		ExpiresIn:    3600,
	}, nil
}

func TestOpenAIManualRefreshSharesOAuthRefreshAPILock(t *testing.T) {
	account := openAIRefreshTestAccount()
	account.Credentials["expires_at"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	account.Credentials["chatgpt_account_id"] = "acct-shared-lock"
	account.Credentials["chatgpt_user_id"] = "user-shared-lock"
	repo := &refreshAPIAccountRepo{account: account}
	refreshAPI := NewOAuthRefreshAPI(repo, nil)

	client := &blockingOpenAIOAuthClient{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	svc := NewOpenAIOAuthService(nil, client)
	defer svc.Stop()
	svc.accountRepo = repo
	svc.SetRefreshAPI(refreshAPI)

	executor := NewOpenAITokenRefresher(svc, repo)
	var wg sync.WaitGroup
	wg.Add(1)
	var bgRes *OAuthRefreshResult
	var bgErr error
	go func() {
		defer wg.Done()
		bgRes, bgErr = refreshAPI.RefreshIfNeeded(context.Background(), account, executor, 5*time.Minute)
	}()

	<-client.started

	manualDone := make(chan *Account, 1)
	manualErrCh := make(chan error, 1)
	go func() {
		updated, err := svc.RefreshAndSaveAccountToken(context.Background(), snapshotOAuthRefreshAccount(account))
		manualErrCh <- err
		manualDone <- updated
	}()

	time.Sleep(40 * time.Millisecond)
	close(client.release)
	wg.Wait()

	require.NoError(t, bgErr)
	require.NotNil(t, bgRes)
	require.True(t, bgRes.Refreshed)

	require.NoError(t, <-manualErrCh)
	manualUpdated := <-manualDone
	require.NotNil(t, manualUpdated)
	require.Equal(t, "rotated-access", manualUpdated.GetOpenAIAccessToken())
	require.Equal(t, int32(1), client.calls.Load(), "manual and background refresh must not submit the same refresh token twice")
}

func TestOpenAIUpstreamHealthClassification_ResetCreditsGeneric401IsPermissionDenied(t *testing.T) {
	a := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"refresh_token": "refresh",
		},
	}

	generic := classifyOpenAIUpstreamHealth(a, "reset_credits", http.StatusUnauthorized, []byte(`{"detail":"Unauthorized"}`))
	require.Equal(t, "permission_denied", generic.Kind)

	revoked := classifyOpenAIUpstreamHealth(a, "reset_credits", http.StatusUnauthorized, []byte(`{"error":{"code":"token_revoked"}}`))
	require.Equal(t, "auth_invalid", revoked.Kind)

	quotaGeneric := classifyOpenAIUpstreamHealth(a, "quota", http.StatusUnauthorized, []byte(`{"detail":"Unauthorized"}`))
	require.Equal(t, "auth_invalid", quotaGeneric.Kind)
}

func TestValidateAndSanitizeOfficialOpenAIRedirectRequest_EnforcesSameOriginHTTPS(t *testing.T) {
	originReq := httptest.NewRequest(http.MethodPost, "https://api.openai.com/v1/responses", nil)

	// Cross-origin redirect from official OpenAI must be refused.
	crossHost := httptest.NewRequest(http.MethodPost, "https://evil.example/v1/responses", nil)
	require.Error(t, ValidateAndSanitizeOfficialOpenAIRedirectRequest(crossHost, []*http.Request{originReq}))

	// Plaintext HTTP downgrade from official OpenAI must be refused.
	downgrade := httptest.NewRequest(http.MethodPost, "http://api.openai.com/v1/responses", nil)
	require.Error(t, ValidateAndSanitizeOfficialOpenAIRedirectRequest(downgrade, []*http.Request{originReq}))

	// Cross-boundary non-idempotent POST redirecting onto official OpenAI must be refused.
	thirdPartyOrigin := httptest.NewRequest(http.MethodPost, "https://relay.example/v1/responses", nil)
	intoOpenAI := httptest.NewRequest(http.MethodPost, "https://api.openai.com/v1/responses", nil)
	require.Error(t, ValidateAndSanitizeOfficialOpenAIRedirectRequest(intoOpenAI, []*http.Request{thirdPartyOrigin}))

	// Same-origin HTTPS redirect on official OpenAI is allowed and strips geo headers.
	sameOrigin := httptest.NewRequest(http.MethodPost, "https://api.openai.com/v1/responses?v=2", nil)
	sameOrigin.Header.Set("Accept-Language", "zh-CN")
	sameOrigin.Header.Set("CF-IPCountry", "CN")
	require.NoError(t, ValidateAndSanitizeOfficialOpenAIRedirectRequest(sameOrigin, []*http.Request{originReq}))
	require.Empty(t, sameOrigin.Header.Get("Accept-Language"))
	require.Empty(t, sameOrigin.Header.Get("CF-IPCountry"))
}

type conditionalTempUnschedCacheStub struct {
	tempUnschedCacheStub
	prefixDeletes []string
}

func (s *conditionalTempUnschedCacheStub) DeleteTempUnschedIfErrorPrefix(_ context.Context, _ int64, prefix string) (bool, error) {
	s.prefixDeletes = append(s.prefixDeletes, prefix)
	return true, nil
}

func TestTokenRefreshService_OpenAIPostRefreshPreservesNonAuthTempUnschedulable(t *testing.T) {
	until := time.Now().Add(30 * time.Minute)
	account := &Account{
		ID:                      888,
		Platform:                PlatformOpenAI,
		Type:                    AccountTypeOAuth,
		Status:                  StatusActive,
		TempUnschedulableUntil:  &until,
		TempUnschedulableReason: "scheduling threshold reached",
	}
	repo := &tokenRefreshAccountRepo{accountsByID: map[int64]*Account{account.ID: account}}
	tempCache := &conditionalTempUnschedCacheStub{}
	svc := &TokenRefreshService{
		accountRepo:      repo,
		tempUnschedCache: tempCache,
	}

	// Non-auth pause (clearedAuthTempUnsched=false): must NOT clear DB or Redis temp unsched.
	svc.postRefreshActions(context.Background(), account, false)
	require.Zero(t, repo.clearTempCalls)
	require.Zero(t, tempCache.deleteCalls)
	require.Empty(t, tempCache.prefixDeletes)

	// Auth pause cleared atomically by DB transaction (clearedAuthTempUnsched=true):
	// must only invoke prefix-conditional Redis deletion (never unconditional DeleteTempUnsched).
	account.TempUnschedulableUntil = nil
	account.TempUnschedulableReason = ""
	svc.postRefreshActions(context.Background(), account, true)
	require.Zero(t, repo.clearTempCalls)
	require.Zero(t, tempCache.deleteCalls)
	require.Equal(t, []string{"OAuth 401: "}, tempCache.prefixDeletes)
}

func TestOpenAIGatewayService_ForwardResponsesInputTokens_OAuthAndBodyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1) OAuth estimates locally without hitting api.openai.com.
	oauthAccount := &Account{
		ID:          701,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Credentials: map[string]any{"access_token": "oauth-at"},
	}
	reqBody := []byte(`{"model":"gpt-5.4","input":[{"role":"user","content":"hello world"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", bytes.NewReader(reqBody))
	upstream := &httpUpstreamRecorder{}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	require.NoError(t, svc.ForwardResponsesInputTokens(context.Background(), c, oauthAccount, reqBody))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Nil(t, upstream.lastReq, "OAuth responses input_tokens must estimate locally without upstream call")

	// 2) Platform API key enforces upstream response body size limit.
	apiKeyAccount := &Account{
		ID:          702,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "sk-test"},
	}
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", bytes.NewReader(reqBody))
	oversizedCfg := &config.Config{}
	oversizedCfg.Gateway.UpstreamResponseReadMaxBytes = 16
	upstream2 := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("a"), 64))),
	}}
	svc2 := &OpenAIGatewayService{cfg: oversizedCfg, httpUpstream: upstream2}
	err := svc2.ForwardResponsesInputTokens(context.Background(), c2, apiKeyAccount, reqBody)
	require.ErrorIs(t, err, ErrUpstreamResponseBodyTooLarge)
	require.Equal(t, http.StatusBadGateway, rec2.Code)
}

func TestAccountUsageService_ProbeOpenAICodexSnapshotHeadersAndCacheKey(t *testing.T) {
	var capturedHeaders http.Header
	var capturedBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeaders = r.Header.Clone()
		_ = json.NewDecoder(r.Body).Decode(&capturedBody)
		w.Header().Set("x-codex-primary-used-percent", "12.5")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	origURL := openAICodexUsageProbeURL
	openAICodexUsageProbeURL = server.URL
	defer func() { openAICodexUsageProbeURL = origURL }()

	account := &Account{
		ID:       909,
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":       "probe-token",
			"chatgpt_account_id": "acct-probe",
		},
	}
	svc := &AccountUsageService{}
	updates, err := svc.probeOpenAICodexSnapshot(context.Background(), account)
	require.NoError(t, err)
	require.NotEmpty(t, updates)
	require.Contains(t, capturedHeaders.Get("X-Codex-Beta-Features"), "remote_compaction_v2")
	sessionID := capturedHeaders.Get("Session_ID")
	require.NotEmpty(t, sessionID)
	require.Equal(t, sessionID+":0", capturedHeaders.Get("X-Codex-Window-ID"))
	require.Equal(t, sessionID, capturedBody["prompt_cache_key"])
}

func TestOpenAIRound2HardeningFixes(t *testing.T) {
	t.Run("F03_proxy_unavailable_with_access_denied_text_is_retryable", func(t *testing.T) {
		proxyErr := infraerrors.Newf(http.StatusBadGateway, "ACCOUNT_PROXY_UNAVAILABLE", "account 1 proxy 2 lookup failed: access_denied")
		require.False(t, isNonRetryableRefreshError(proxyErr))
	})

	t.Run("F04_ws_auth_owner_uses_jwt_and_isolates_unknown_owner", func(t *testing.T) {
		// Unidentified OAuth account with no metadata must isolate different Bearer tokens.
		bare := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
		k1 := normalizeOpenAIWSAuthOwner(bare, http.Header{"Authorization": []string{"Bearer opaque-a"}})
		k2 := normalizeOpenAIWSAuthOwner(bare, http.Header{"Authorization": []string{"Bearer opaque-b"}})
		require.NotEqual(t, k1, k2)

		// Identical Bearer token keeps the same key even when mutable email/client_id changes.
		jwt1 := makeTestOpenAIJWTForHardening("Sub-CaseA", "user-1", "acct-1", "sig-1")
		ownerA := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "acct-1", "email": "old@example.com"}}
		ownerAEnriched := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": "acct-1", "email": "new@example.com", "client_id": "cid-new"}}
		require.Equal(t,
			normalizeOpenAIWSAuthOwner(ownerA, http.Header{"Authorization": []string{"Bearer " + jwt1}}),
			normalizeOpenAIWSAuthOwner(ownerAEnriched, http.Header{"Authorization": []string{"Bearer " + jwt1}}),
		)

		// Different Bearer token (even with matching JWT claims) isolates so upstream always verifies handshake auth.
		jwt2 := makeTestOpenAIJWTForHardening("Sub-CaseA", "user-1", "acct-1", "sig-2")
		require.NotEqual(t,
			normalizeOpenAIWSAuthOwner(ownerA, http.Header{"Authorization": []string{"Bearer " + jwt1}}),
			normalizeOpenAIWSAuthOwner(ownerA, http.Header{"Authorization": []string{"Bearer " + jwt2}}),
		)

		// Agent Identity rotating its private key with the same runtime/task IDs must isolate.
		agentA := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
			openAIAuthModeCredentialKey: OpenAIAuthModeAgentIdentity,
			"agent_runtime_id":          "rt-1",
			"task_id":                   "task-1",
			"agent_private_key":         "key-material-v1",
		}}
		agentB := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{
			openAIAuthModeCredentialKey: OpenAIAuthModeAgentIdentity,
			"agent_runtime_id":          "rt-1",
			"task_id":                   "task-1",
			"agent_private_key":         "key-material-v2",
		}}
		require.NotEqual(t, normalizeOpenAIWSAuthOwner(agentA, nil), normalizeOpenAIWSAuthOwner(agentB, nil))
	})

	t.Run("F06_force_refresh_rejects_non_refreshable_and_detects_cross_owner_reauth", func(t *testing.T) {
		setupAcct := &Account{ID: 55, Platform: PlatformOpenAI, Type: AccountTypeSetupToken}
		repo := &refreshAPIAccountRepo{account: setupAcct}
		refreshAPI := NewOAuthRefreshAPI(repo, nil)
		svc := NewOpenAIOAuthService(nil, nil)
		defer svc.Stop()
		svc.accountRepo = repo
		svc.SetRefreshAPI(refreshAPI)

		_, err := svc.RefreshAndSaveAccountToken(context.Background(), setupAcct)
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, infraerrors.Code(err))

		// Cross-owner reauthorization while waiting on lock returns Superseded (409).
		before := &Account{
			ID: 56, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "at-1", "refresh_token": "rt-1", "chatgpt_account_id": "acct-old"},
		}
		after := &Account{
			ID: 56, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"access_token": "at-2", "refresh_token": "rt-2", "chatgpt_account_id": "acct-new"},
		}
		repo2 := &refreshAPIAccountRepo{account: after}
		refreshAPI2 := NewOAuthRefreshAPI(repo2, nil)
		svc2 := NewOpenAIOAuthService(nil, nil)
		defer svc2.Stop()
		svc2.accountRepo = repo2
		svc2.SetRefreshAPI(refreshAPI2)

		_, err = svc2.RefreshAndSaveAccountToken(context.Background(), before)
		require.Error(t, err)
		require.Equal(t, "OPENAI_REFRESH_SUPERSEDED", infraerrors.Reason(err))
	})

	t.Run("F08_probe_prompt_cache_key_matches_session_fingerprint_header", func(t *testing.T) {
		fpAccount := &Account{
			ID:       910,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Extra: map[string]any{
				codexFingerprintModeExtraKey: "session",
				codexFingerprintSeedExtraKey: "11111111-1111-4111-8111-111111111111",
			},
		}
		baseSessionID := compactProbeSessionID(fpAccount.ID)
		sessionID, fpIDs := resolveOpenAICodexProbeSession(fpAccount, baseSessionID)
		require.NotNil(t, fpIDs)
		require.Equal(t, fpIDs.sessionID, sessionID)
		require.NotEqual(t, baseSessionID, sessionID)
		req := httptest.NewRequest(http.MethodPost, chatgptCodexAPIURL, nil)
		applyOpenAICodexProbeRequestHeaders(req, fpAccount, []byte(`{"model":"gpt-5.4"}`), sessionID, fpIDs, "")
		require.Equal(t, sessionID, req.Header.Get("Session_ID"))
		require.Equal(t, sessionID, req.Header.Get("Session-Id"))
		require.Equal(t, fpIDs.windowID, req.Header.Get("X-Codex-Window-ID"))
		require.Equal(t, fpIDs.threadID, req.Header.Get("Thread-Id"))
	})

	t.Run("F11_multihop_redirect_leaving_official_openai_is_refused", func(t *testing.T) {
		hop0 := httptest.NewRequest(http.MethodGet, "https://relay.example/start", nil)
		hop1 := httptest.NewRequest(http.MethodGet, "https://api.openai.com/v1/models", nil)
		hop2 := httptest.NewRequest(http.MethodGet, "https://evil.example/leak", nil)
		require.Error(t, ValidateAndSanitizeOfficialOpenAIRedirectRequest(hop2, []*http.Request{hop0, hop1}))
	})

	t.Run("F12_servertiming_roundtripper_forwards_CloseIdleConnections", func(t *testing.T) {
		closed := false
		base := &closeIdleSpyRoundTripper{onClose: func() { closed = true }}
		wrapped := servertiming.WrapRoundTripper(base)
		client := &http.Client{Transport: wrapped}
		client.CloseIdleConnections()
		require.True(t, closed)
	})
}

type closeIdleSpyRoundTripper struct {
	onClose func()
}

func (c *closeIdleSpyRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func (c *closeIdleSpyRoundTripper) CloseIdleConnections() {
	if c.onClose != nil {
		c.onClose()
	}
}

func makeTestOpenAIJWTForHardening(sub, chatgptUserID, chatgptAccountID, sig string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	authClaims := map[string]any{}
	if chatgptUserID != "" {
		authClaims["chatgpt_user_id"] = chatgptUserID
	}
	if chatgptAccountID != "" {
		authClaims["chatgpt_account_id"] = chatgptAccountID
	}
	claims := map[string]any{
		"https://api.openai.com/auth": authClaims,
	}
	if sub != "" {
		claims["sub"] = sub
	}
	rawPayload, _ := json.Marshal(claims)
	payload := base64.RawURLEncoding.EncodeToString(rawPayload)
	return header + "." + payload + "." + sig
}

type ownedLockTestCache struct {
	mu     sync.Mutex
	owners map[string]string
}

func (c *ownedLockTestCache) GetAccessToken(context.Context, string) (string, error) { return "", nil }
func (c *ownedLockTestCache) SetAccessToken(context.Context, string, string, time.Duration) error {
	return nil
}
func (c *ownedLockTestCache) DeleteAccessToken(context.Context, string) error { return nil }
func (c *ownedLockTestCache) AcquireRefreshLock(context.Context, string, time.Duration) (bool, error) {
	return false, errors.New("unexpected non-owned lock call")
}
func (c *ownedLockTestCache) ReleaseRefreshLock(context.Context, string) error {
	return errors.New("unexpected non-owned release call")
}
func (c *ownedLockTestCache) AcquireOwnedRefreshLock(_ context.Context, cacheKey, owner string, _ time.Duration) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owners == nil {
		c.owners = make(map[string]string)
	}
	if existing, ok := c.owners[cacheKey]; ok && existing != "" {
		return false, nil
	}
	c.owners[cacheKey] = owner
	return true, nil
}
func (c *ownedLockTestCache) ReleaseOwnedRefreshLock(_ context.Context, cacheKey, owner string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owners[cacheKey] == owner {
		delete(c.owners, cacheKey)
	}
	return nil
}

type stubForceRefreshExecutor struct {
	cacheKey string
	refresh  func(ctx context.Context, account *Account) (map[string]any, error)
}

func (e *stubForceRefreshExecutor) CanRefresh(account *Account) bool {
	return account != nil && account.Platform == PlatformOpenAI && account.Type == AccountTypeOAuth
}
func (e *stubForceRefreshExecutor) NeedsRefresh(*Account, time.Duration) bool { return true }
func (e *stubForceRefreshExecutor) Refresh(ctx context.Context, account *Account) (map[string]any, error) {
	return e.refresh(ctx, account)
}
func (e *stubForceRefreshExecutor) CacheKey(*Account) string { return e.cacheKey }

type casOpenAIRefreshRepo struct {
	AccountRepository
	mu        sync.Mutex
	account   *Account
	persisted map[string]any
}

func (r *casOpenAIRefreshRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.account == nil || r.account.ID != id {
		return nil, ErrAccountNotFound
	}
	return snapshotOAuthRefreshAccount(r.account), nil
}

func (r *casOpenAIRefreshRepo) UpdateOpenAIOAuthCredentialsIfUnchanged(_ context.Context, id int64, _ map[string]any, _ *int64, newCreds map[string]any) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.account == nil || r.account.ID != id {
		return false, nil
	}
	r.persisted = shallowCopyMap(newCreds)
	r.account.Credentials = shallowCopyMap(newCreds)
	return true, nil
}

func TestOpenAIRound3CrossReviewFixes(t *testing.T) {
	t.Run("R02_WithRefreshLock_decouples_tx_ctx_from_upstream_cancel", func(t *testing.T) {
		acct := &Account{
			ID:       701,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token":       makeTestOpenAIJWTForHardening("sub-701", "user-701", "acct-701", "s1"),
				"refresh_token":      "rt-old",
				"chatgpt_account_id": "acct-701",
			},
		}
		repo := &casOpenAIRefreshRepo{account: snapshotOAuthRefreshAccount(acct)}
		api := NewOAuthRefreshAPI(repo, &ownedLockTestCache{})

		reqCtx, cancelReq := context.WithCancel(context.Background())
		executor := &stubForceRefreshExecutor{
			cacheKey: "openai:701",
			refresh: func(upstreamCtx context.Context, _ *Account) (map[string]any, error) {
				// Simulate client disconnect right after upstream already rotated token.
				cancelReq()
				require.ErrorIs(t, upstreamCtx.Err(), context.Canceled)
				return map[string]any{
					"access_token":       makeTestOpenAIJWTForHardening("sub-701", "user-701", "acct-701", "s2"),
					"refresh_token":      "rt-new",
					"chatgpt_account_id": "acct-701",
				}, nil
			},
		}

		var txCtxAliveAfterUpstreamCancel bool
		res, lockHeld, err := api.WithRefreshLock(reqCtx, acct, executor, func(txCtx context.Context) (*Account, error) {
			forceRes, forceErr := api.ForceRefresh(txCtx, acct, executor)
			txCtxAliveAfterUpstreamCancel = txCtx.Err() == nil
			if forceErr != nil {
				return nil, forceErr
			}
			return forceRes.Account, nil
		})
		require.NoError(t, err)
		require.False(t, lockHeld)
		require.True(t, txCtxAliveAfterUpstreamCancel, "outer tx context must stay alive for bounded persist after upstream rotation")
		require.NotNil(t, res)
		require.Equal(t, "rt-new", repo.persisted["refresh_token"])
	})

	t.Run("F02_owned_lock_expiry_handoff_cannot_delete_new_owner", func(t *testing.T) {
		cache := &ownedLockTestCache{}
		ok, err := cache.AcquireOwnedRefreshLock(context.Background(), "openai:808", "owner-A", time.Minute)
		require.NoError(t, err)
		require.True(t, ok)

		// Simulate TTL expiry in Redis and worker B acquiring the same lock key.
		cache.mu.Lock()
		cache.owners["openai:808"] = "owner-B"
		cache.mu.Unlock()

		// Stale owner-A release must NOT delete owner-B's lock.
		require.NoError(t, cache.ReleaseOwnedRefreshLock(context.Background(), "openai:808", "owner-A"))
		cache.mu.Lock()
		require.Equal(t, "owner-B", cache.owners["openai:808"])
		cache.mu.Unlock()
	})

	t.Run("R03_proxy_unavailable_with_invalid_client_text_is_not_shared_provider_or_non_retryable", func(t *testing.T) {
		proxyErr := infraerrors.Newf(http.StatusBadGateway, "ACCOUNT_PROXY_UNAVAILABLE", "proxy lookup failed: invalid_client")
		require.False(t, isSharedProviderRefreshError(proxyErr))
		require.False(t, isNonRetryableRefreshError(proxyErr))

		proxyID := int64(77)
		acctWithUnresolvedProxy := &Account{
			ID:       702,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			ProxyID:  &proxyID,
			Credentials: map[string]any{
				"access_token": "at-702",
			},
		}
		gw := &OpenAIGatewayService{}
		_, err := gw.FetchCodexModelsManifest(context.Background(), acctWithUnresolvedProxy, "", "")
		require.Error(t, err)
		require.Equal(t, "ACCOUNT_PROXY_UNAVAILABLE", infraerrors.Reason(err))
	})

	t.Run("R05_missing_owner_evidence_fails_closed_and_invalid_grant_cross_owner_is_superseded", func(t *testing.T) {
		// Neither snapshot has verifiable owner identity -> must NOT claim same owner.
		bareBefore := &Account{ID: 703, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"refresh_token": "rt-1"}}
		bareAfter := &Account{ID: 703, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"refresh_token": "rt-2"}}
		require.False(t, sameOpenAIOAuthOwner(bareBefore, bareAfter))

		// invalid_grant race recovery against a concurrently reauthorized different owner returns Superseded.
		used := &Account{
			ID: 704, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"refresh_token": "rt-old", "chatgpt_account_id": "acct-old"},
		}
		reauthed := &Account{
			ID: 704, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"refresh_token": "rt-reauth", "chatgpt_account_id": "acct-other"},
		}
		repo := &casOpenAIRefreshRepo{account: snapshotOAuthRefreshAccount(used)}
		api := NewOAuthRefreshAPI(repo, nil)
		executor := &stubForceRefreshExecutor{
			cacheKey: "openai:704",
			refresh: func(_ context.Context, _ *Account) (map[string]any, error) {
				// Simulate concurrent cross-owner reauthorization writing DB while refresh was in flight.
				repo.mu.Lock()
				repo.account = snapshotOAuthRefreshAccount(reauthed)
				repo.mu.Unlock()
				return nil, errors.New("token refresh failed: invalid_grant")
			},
		}
		res, err := api.ForceRefresh(context.Background(), used, executor)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.True(t, res.Superseded)
	})

	t.Run("R08_probe_token_resolution_fails_closed_when_reloaded_snapshot_mismatches", func(t *testing.T) {
		staleAccount := &Account{
			ID: 705, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"access_token": "at-old", "chatgpt_account_id": "acct-old"},
		}
		// DB already moved on to at-other while cache returned at-cached.
		dbAccount := &Account{
			ID: 705, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"access_token": "at-other", "chatgpt_account_id": "acct-other"},
		}
		repo := &casOpenAIRefreshRepo{account: dbAccount}
		provider := &OpenAITokenProvider{
			tokenCache: &staticTokenCacheForHardening{token: "at-cached"},
		}
		_, _, err := resolveOpenAIOAuthProbeAccessToken(context.Background(), repo, nil, provider, staleAccount)
		require.Error(t, err)
		require.Contains(t, err.Error(), "does not match current account snapshot")
	})

	t.Run("T01_WithRefreshLock_degraded_redis_still_reserves_persist_window_before_tx_deadline", func(t *testing.T) {
		acct := &Account{
			ID:       706,
			Platform: PlatformOpenAI,
			Type:     AccountTypeOAuth,
			Status:   StatusActive,
			Credentials: map[string]any{
				"access_token":       makeTestOpenAIJWTForHardening("sub-706", "user-706", "acct-706", "s1"),
				"refresh_token":      "rt-old",
				"chatgpt_user_id":    "user-706",
				"chatgpt_account_id": "acct-706",
			},
		}
		repo := &casOpenAIRefreshRepo{account: snapshotOAuthRefreshAccount(acct)}
		api := NewOAuthRefreshAPI(repo, &failingLockCacheForHardening{})

		reqCtx, cancelReq := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancelReq()

		var txDeadline, upstreamDeadline time.Time
		executor := &stubForceRefreshExecutor{
			cacheKey: "openai:706",
			refresh: func(upstreamCtx context.Context, _ *Account) (map[string]any, error) {
				var ok bool
				upstreamDeadline, ok = upstreamCtx.Deadline()
				require.True(t, ok, "degraded local-lock branch must still bound upstreamCtx deadline")
				return map[string]any{
					"access_token":       makeTestOpenAIJWTForHardening("sub-706", "user-706", "acct-706", "s2"),
					"refresh_token":      "rt-new",
					"chatgpt_user_id":    "user-706",
					"chatgpt_account_id": "acct-706",
				}, nil
			},
		}
		_, lockHeld, err := api.WithRefreshLock(reqCtx, acct, executor, func(txCtx context.Context) (*Account, error) {
			var ok bool
			txDeadline, ok = txCtx.Deadline()
			require.True(t, ok)
			res, forceErr := api.ForceRefresh(txCtx, acct, executor)
			if forceErr != nil {
				return nil, forceErr
			}
			return res.Account, nil
		})
		require.NoError(t, err)
		require.False(t, lockHeld)
		persistReserve := defaultOpenAIRefreshPersistTimeout + defaultRefreshRepositorySyncTimeout + defaultRefreshPostPersistCleanupTimeout
		require.GreaterOrEqual(t, txDeadline.Sub(upstreamDeadline), persistReserve-50*time.Millisecond,
			"txDeadline must leave full persist reserve after upstreamDeadline even when Redis lock fails")
	})

	t.Run("T02_probe_outbound_account_uses_reloaded_rebound_proxy", func(t *testing.T) {
		staleDirect := &Account{
			ID: 707, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"access_token": "at-old"},
		}
		newProxyID := int64(88)
		reboundDB := &Account{
			ID: 707, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			ProxyID:     &newProxyID,
			Proxy:       &Proxy{ID: newProxyID, Protocol: "http", Host: "10.0.0.88", Port: 8080},
			Credentials: map[string]any{"access_token": "at-new"},
		}
		repo := &casOpenAIRefreshRepo{account: reboundDB}
		provider := &OpenAITokenProvider{
			tokenCache: &staticTokenCacheForHardening{token: "at-new"},
		}
		tok, resolved, err := resolveOpenAIOAuthProbeAccessToken(context.Background(), repo, nil, provider, staleDirect)
		require.NoError(t, err)
		require.Equal(t, "at-new", tok)
		outbound := resolveEffectiveOpenAIOutboundAccount(staleDirect, resolved)
		proxyURL, proxyErr := resolveStrictAccountProxyURL(context.Background(), nil, outbound)
		require.NoError(t, proxyErr)
		require.Equal(t, "http://10.0.0.88:8080", proxyURL)
	})

	t.Run("T04_shared_workspace_alone_and_rt_to_pat_switch_return_superseded", func(t *testing.T) {
		// Same workspace without verifiable user principal must fail closed.
		wsOnlyA := &Account{
			ID: 708, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"refresh_token": "rt-a", "chatgpt_account_id": "ws-shared"},
		}
		wsOnlyB := &Account{
			ID: 708, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Credentials: map[string]any{"refresh_token": "rt-b", "chatgpt_account_id": "ws-shared"},
		}
		require.False(t, sameOpenAIOAuthOwner(wsOnlyA, wsOnlyB))

		// RT-only OAuth switched concurrently to AT-only PAT must return Superseded.
		rtOnlyBefore := &Account{
			ID: 709, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"refresh_token": "rt-old", "chatgpt_user_id": "user-709"},
		}
		patAfter := &Account{
			ID: 709, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"access_token": "pat-token", "auth_mode": "pat"},
		}
		repo := &casOpenAIRefreshRepo{account: patAfter}
		api := NewOAuthRefreshAPI(repo, nil)
		executor := &stubForceRefreshExecutor{
			cacheKey: "openai:709",
			refresh: func(context.Context, *Account) (map[string]any, error) {
				t.Fatal("executor.Refresh must not run when account switched from OAuth to PAT while waiting")
				return nil, nil
			},
		}
		res, err := api.ForceRefresh(context.Background(), rtOnlyBefore, executor)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.True(t, res.Superseded)

		// Empty-token OAuth account newly authorized while waiting must return Superseded.
		emptyBefore := &Account{
			ID: 710, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{},
		}
		newlyAuthed := &Account{
			ID: 710, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive,
			Credentials: map[string]any{"access_token": "at-new", "refresh_token": "rt-new", "chatgpt_user_id": "user-710"},
		}
		repo2 := &casOpenAIRefreshRepo{account: newlyAuthed}
		api2 := NewOAuthRefreshAPI(repo2, nil)
		res2, err := api2.ForceRefresh(context.Background(), emptyBefore, &stubForceRefreshExecutor{
			cacheKey: "openai:710",
			refresh: func(context.Context, *Account) (map[string]any, error) {
				t.Fatal("executor.Refresh must not run on newly authorized tokens")
				return nil, nil
			},
		})
		require.NoError(t, err)
		require.NotNil(t, res2)
		require.True(t, res2.Superseded)
	})
}

type failingLockCacheForHardening struct{}

func (c *failingLockCacheForHardening) GetAccessToken(context.Context, string) (string, error) {
	return "", nil
}
func (c *failingLockCacheForHardening) SetAccessToken(context.Context, string, string, time.Duration) error {
	return nil
}
func (c *failingLockCacheForHardening) DeleteAccessToken(context.Context, string) error { return nil }
func (c *failingLockCacheForHardening) AcquireRefreshLock(context.Context, string, time.Duration) (bool, error) {
	return false, errors.New("redis connection refused")
}
func (c *failingLockCacheForHardening) ReleaseRefreshLock(context.Context, string) error { return nil }
func (c *failingLockCacheForHardening) AcquireOwnedRefreshLock(context.Context, string, string, time.Duration) (bool, error) {
	return false, errors.New("redis connection refused")
}
func (c *failingLockCacheForHardening) ReleaseOwnedRefreshLock(context.Context, string, string) error {
	return nil
}

type staticTokenCacheForHardening struct {
	token string
}

func (c *staticTokenCacheForHardening) GetAccessToken(context.Context, string) (string, error) {
	return c.token, nil
}
func (c *staticTokenCacheForHardening) SetAccessToken(context.Context, string, string, time.Duration) error {
	return nil
}
func (c *staticTokenCacheForHardening) DeleteAccessToken(context.Context, string) error { return nil }
func (c *staticTokenCacheForHardening) AcquireRefreshLock(context.Context, string, time.Duration) (bool, error) {
	return true, nil
}
func (c *staticTokenCacheForHardening) ReleaseRefreshLock(context.Context, string) error { return nil }
