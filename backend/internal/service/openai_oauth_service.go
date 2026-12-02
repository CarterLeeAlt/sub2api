package service

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/google/uuid"
)

// OpenAIOAuthService handles OpenAI OAuth authentication flows
type OpenAIOAuthService struct {
	accountRepo                AccountRepository
	cacheInvalidator           TokenCacheInvalidator
	refreshAPI                 *OAuthRefreshAPI
	sessionStore               *openai.SessionStore
	proxyRepo                  ProxyRepository
	oauthClient                OpenAIOAuthClient
	privacyClientFactory       PrivacyClientFactory
	scopedPrivacyClientFactory ScopedPrivacyClientFactory
}

// NewOpenAIOAuthService creates a new OpenAI OAuth service
func NewOpenAIOAuthService(proxyRepo ProxyRepository, oauthClient OpenAIOAuthClient) *OpenAIOAuthService {
	return &OpenAIOAuthService{
		sessionStore: openai.NewSessionStore(),
		proxyRepo:    proxyRepo,
		oauthClient:  oauthClient,
	}
}

// SetRefreshAPI 注入统一 OAuth 刷新 API，使手动刷新与后台/请求路径共用同一刷新锁与凭据重读逻辑。
func (s *OpenAIOAuthService) SetRefreshAPI(api *OAuthRefreshAPI) {
	s.refreshAPI = api
}

// SetPrivacyClientFactory 注入浏览器指纹客户端工厂，
// 用于调用 chatgpt.com/backend-api 获取账号信息（plan_type 等）。
func (s *OpenAIOAuthService) SetPrivacyClientFactory(factory PrivacyClientFactory) {
	s.privacyClientFactory = factory
}

// SetScopedPrivacyClientFactory 注入按账号/会话隔离的浏览器指纹客户端工厂。
func (s *OpenAIOAuthService) SetScopedPrivacyClientFactory(factory ScopedPrivacyClientFactory) {
	s.scopedPrivacyClientFactory = factory
}

// OpenAIAuthURLResult contains the authorization URL and session info
type OpenAIAuthURLResult struct {
	AuthURL   string `json:"auth_url"`
	SessionID string `json:"session_id"`
}

// GenerateAuthURL generates an OpenAI OAuth authorization URL
func (s *OpenAIOAuthService) GenerateAuthURL(ctx context.Context, proxyID *int64, redirectURI, platform string) (*OpenAIAuthURLResult, error) {
	// Generate PKCE values
	state, err := openai.GenerateState()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_STATE_FAILED", "failed to generate state: %v", err)
	}

	codeVerifier, err := openai.GenerateCodeVerifier()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_VERIFIER_FAILED", "failed to generate code verifier: %v", err)
	}

	codeChallenge := openai.GenerateCodeChallenge(codeVerifier)

	// Generate session ID
	sessionID, err := openai.GenerateSessionID()
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_OAUTH_SESSION_FAILED", "failed to generate session ID: %v", err)
	}

	// Get proxy URL if specified
	var proxyURL string
	if proxyID != nil {
		proxy, err := s.proxyRepo.GetByID(ctx, *proxyID)
		if err != nil {
			return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_OAUTH_PROXY_NOT_FOUND", "proxy not found: %v", err)
		}
		if proxy != nil {
			proxyURL = proxy.URL()
		}
	}

	// Use default redirect URI if not specified
	if redirectURI == "" {
		redirectURI = openai.DefaultRedirectURI
	}
	normalizedPlatform := normalizeOpenAIOAuthPlatform(platform)
	clientID, _ := openai.OAuthClientConfigByPlatform(normalizedPlatform)

	// Store session
	session := &openai.OAuthSession{
		State:        state,
		CodeVerifier: codeVerifier,
		ClientID:     clientID,
		RedirectURI:  redirectURI,
		ProxyURL:     proxyURL,
		CreatedAt:    time.Now(),
	}
	s.sessionStore.Set(sessionID, session)

	// Build authorization URL
	authURL := openai.BuildAuthorizationURLForPlatform(state, codeChallenge, redirectURI, normalizedPlatform)

	return &OpenAIAuthURLResult{
		AuthURL:   authURL,
		SessionID: sessionID,
	}, nil
}

// OpenAIExchangeCodeInput represents the input for code exchange
type OpenAIExchangeCodeInput struct {
	SessionID   string
	Code        string
	State       string
	RedirectURI string
	ProxyID     *int64
}

// OpenAITokenInfo represents the token information for OpenAI
type OpenAITokenInfo struct {
	AccessToken                string `json:"access_token"`
	RefreshToken               string `json:"refresh_token"`
	IDToken                    string `json:"id_token,omitempty"`
	ExpiresIn                  int64  `json:"expires_in"`
	ExpiresAt                  int64  `json:"expires_at"`
	ClientID                   string `json:"client_id,omitempty"`
	AuthMode                   string `json:"auth_mode,omitempty"`
	Email                      string `json:"email,omitempty"`
	ChatGPTAccountID           string `json:"chatgpt_account_id,omitempty"`
	ChatGPTUserID              string `json:"chatgpt_user_id,omitempty"`
	ChatGPTAccountFedRAMP      bool   `json:"chatgpt_account_is_fedramp,omitempty"`
	OrganizationID             string `json:"organization_id,omitempty"`
	PlanType                   string `json:"plan_type,omitempty"`
	SubscriptionExpiresAt      string `json:"subscription_expires_at,omitempty"`
	ClearSubscriptionExpiresAt bool   `json:"-"`
	PrivacyMode                string `json:"privacy_mode,omitempty"`
}

// ExchangeCode exchanges authorization code for tokens
func (s *OpenAIOAuthService) ExchangeCode(ctx context.Context, input *OpenAIExchangeCodeInput) (*OpenAITokenInfo, error) {
	// Get session
	session, ok := s.sessionStore.Get(input.SessionID)
	if !ok {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_SESSION_NOT_FOUND", "session not found or expired")
	}
	if input.State == "" {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_STATE_REQUIRED", "oauth state is required")
	}
	if subtle.ConstantTimeCompare([]byte(input.State), []byte(session.State)) != 1 {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_STATE", "invalid oauth state")
	}

	// Get proxy URL: prefer input.ProxyID, fallback to session.ProxyURL
	proxyURL := session.ProxyURL
	if input.ProxyID != nil {
		proxy, err := s.proxyRepo.GetByID(ctx, *input.ProxyID)
		if err != nil {
			return nil, infraerrors.Newf(http.StatusBadRequest, "OPENAI_OAUTH_PROXY_NOT_FOUND", "proxy not found: %v", err)
		}
		if proxy != nil {
			proxyURL = proxy.URL()
		}
	}

	// Use redirect URI from session or input
	redirectURI := session.RedirectURI
	if input.RedirectURI != "" {
		redirectURI = input.RedirectURI
	}
	clientID := strings.TrimSpace(session.ClientID)
	if clientID == "" {
		clientID = openai.ClientID
	}

	// Use a dedicated ephemeral scope for initial OAuth login so distinct logins
	// never share HTTP/2 connections under account 0.
	loginScope := "ephemeral:" + uuid.NewString()
	exchangeCtx := openai.WithOAuthClientScope(ctx, loginScope)

	// Exchange code for token
	tokenResp, err := s.oauthClient.ExchangeCode(exchangeCtx, input.Code, session.CodeVerifier, redirectURI, proxyURL, clientID)
	if err != nil {
		return nil, err
	}

	// Parse ID token to get user info
	var userInfo *openai.UserInfo
	if tokenResp.IDToken != "" {
		claims, parseErr := openai.ParseIDToken(tokenResp.IDToken)
		if parseErr != nil {
			slog.Warn("openai_oauth_id_token_parse_failed", "error", parseErr)
		} else {
			userInfo = claims.GetUserInfo()
		}
	}

	// Delete session after successful exchange
	s.sessionStore.Delete(input.SessionID)

	tokenInfo := &OpenAITokenInfo{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		IDToken:      tokenResp.IDToken,
		ExpiresIn:    int64(tokenResp.ExpiresIn),
		ExpiresAt:    time.Now().Unix() + int64(tokenResp.ExpiresIn),
		ClientID:     clientID,
	}

	if userInfo != nil {
		tokenInfo.Email = userInfo.Email
		tokenInfo.ChatGPTAccountID = userInfo.ChatGPTAccountID
		tokenInfo.ChatGPTUserID = userInfo.ChatGPTUserID
		tokenInfo.OrganizationID = userInfo.OrganizationID
		tokenInfo.PlanType = userInfo.PlanType
	}

	s.enrichTokenInfoForAccount(ctx, tokenInfo, proxyURL, nil, loginScope)

	return tokenInfo, nil
}

// RefreshToken refreshes an OpenAI OAuth token
func (s *OpenAIOAuthService) RefreshToken(ctx context.Context, refreshToken string, proxyURL string) (*OpenAITokenInfo, error) {
	return s.RefreshTokenWithClientID(ctx, refreshToken, proxyURL, "")
}

// RefreshTokenWithClientID refreshes an OpenAI OAuth token with optional client_id.
func (s *OpenAIOAuthService) RefreshTokenWithClientID(ctx context.Context, refreshToken string, proxyURL string, clientID string) (*OpenAITokenInfo, error) {
	scope := openai.OAuthClientScopeFromContext(ctx)
	if scope == "" {
		scope = "ephemeral:" + uuid.NewString()
	}
	refreshCtx := openai.WithOAuthClientScope(ctx, scope)
	tokenResp, err := s.oauthClient.RefreshTokenWithClientID(refreshCtx, refreshToken, proxyURL, clientID)
	if err != nil {
		return nil, err
	}

	// Parse ID token to get user info
	var userInfo *openai.UserInfo
	if tokenResp.IDToken != "" {
		claims, parseErr := openai.ParseIDToken(tokenResp.IDToken)
		if parseErr != nil {
			slog.Warn("openai_oauth_id_token_parse_failed", "error", parseErr)
		} else {
			userInfo = claims.GetUserInfo()
		}
	}

	tokenInfo := &OpenAITokenInfo{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		IDToken:      tokenResp.IDToken,
		ExpiresIn:    int64(tokenResp.ExpiresIn),
		ExpiresAt:    time.Now().Unix() + int64(tokenResp.ExpiresIn),
	}
	if trimmed := strings.TrimSpace(clientID); trimmed != "" {
		tokenInfo.ClientID = trimmed
	}

	if userInfo != nil {
		tokenInfo.Email = userInfo.Email
		tokenInfo.ChatGPTAccountID = userInfo.ChatGPTAccountID
		tokenInfo.ChatGPTUserID = userInfo.ChatGPTUserID
		tokenInfo.OrganizationID = userInfo.OrganizationID
		tokenInfo.PlanType = userInfo.PlanType
	}

	s.enrichTokenInfoForAccount(ctx, tokenInfo, proxyURL, nil, scope)

	return tokenInfo, nil
}

// refreshTokenWithAccount refreshes an OAuth token for an existing account,
// scoping upstream OAuth & privacy HTTP clients to this account and skipping
// redundant web privacy PATCH and accounts/check/subscriptions calls when the
// account already has confirmed privacy_mode=training_off and valid matching
// unexpired subscription metadata.
func (s *OpenAIOAuthService) refreshTokenWithAccount(ctx context.Context, refreshToken, proxyURL, clientID string, account *Account) (*OpenAITokenInfo, error) {
	scope := "ephemeral:" + uuid.NewString()
	if account != nil && account.ID > 0 {
		scope = fmt.Sprintf("acct:%d", account.ID)
	}
	refreshCtx := openai.WithOAuthClientScope(ctx, scope)
	tokenResp, err := s.oauthClient.RefreshTokenWithClientID(refreshCtx, refreshToken, proxyURL, clientID)
	if err != nil {
		return nil, err
	}

	var userInfo *openai.UserInfo
	if tokenResp.IDToken != "" {
		claims, parseErr := openai.ParseIDToken(tokenResp.IDToken)
		if parseErr != nil {
			slog.Warn("openai_oauth_id_token_parse_failed", "error", parseErr)
		} else {
			userInfo = claims.GetUserInfo()
		}
	}

	tokenInfo := &OpenAITokenInfo{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: tokenResp.RefreshToken,
		IDToken:      tokenResp.IDToken,
		ExpiresIn:    int64(tokenResp.ExpiresIn),
		ExpiresAt:    time.Now().Unix() + int64(tokenResp.ExpiresIn),
	}
	if trimmed := strings.TrimSpace(clientID); trimmed != "" {
		tokenInfo.ClientID = trimmed
	}

	if userInfo != nil {
		tokenInfo.Email = userInfo.Email
		tokenInfo.ChatGPTAccountID = userInfo.ChatGPTAccountID
		tokenInfo.ChatGPTUserID = userInfo.ChatGPTUserID
		tokenInfo.OrganizationID = userInfo.OrganizationID
		tokenInfo.PlanType = userInfo.PlanType
	}

	s.enrichTokenInfoForAccount(ctx, tokenInfo, proxyURL, account, scope)

	return tokenInfo, nil
}

func openAISubscriptionIdentityChanged(tokenInfo *OpenAITokenInfo, account *Account) bool {
	if tokenInfo == nil || account == nil {
		return false
	}
	existingPlan := strings.TrimSpace(account.GetCredential("plan_type"))
	newPlan := strings.TrimSpace(tokenInfo.PlanType)
	if newPlan != "" && existingPlan != "" && !strings.EqualFold(newPlan, existingPlan) {
		return true
	}
	existingAcct := strings.TrimSpace(account.GetCredential("chatgpt_account_id"))
	newAcct := strings.TrimSpace(tokenInfo.ChatGPTAccountID)
	if newAcct != "" && existingAcct != "" && !strings.EqualFold(newAcct, existingAcct) {
		return true
	}
	return false
}

func hasValidUnexpiredOpenAISubscriptionMetadata(tokenInfo *OpenAITokenInfo, account *Account) bool {
	if account == nil {
		return false
	}
	if openAISubscriptionIdentityChanged(tokenInfo, account) {
		return false
	}
	existingPlan := strings.TrimSpace(account.GetCredential("plan_type"))
	newPlan := ""
	if tokenInfo != nil {
		newPlan = strings.TrimSpace(tokenInfo.PlanType)
	}
	effectivePlan := newPlan
	if effectivePlan == "" {
		effectivePlan = existingPlan
	}
	if effectivePlan == "" {
		return false
	}
	expStr := strings.TrimSpace(account.GetCredential("subscription_expires_at"))
	if expStr == "" {
		return false
	}
	expAt, err := time.Parse(time.RFC3339, expStr)
	if err != nil {
		expAt, err = time.Parse(time.RFC3339Nano, expStr)
		if err != nil {
			return false
		}
	}
	return expAt.After(time.Now())
}

// mergeOpenAIRefreshCredentials merges newly refreshed credentials onto the
// previous credentials while clearing stale subscription_expires_at when the
// refreshed token reported a changed plan/account and fresh subscription
// lookup did not yield a new expiry.
func mergeOpenAIRefreshCredentials(oldCreds map[string]any, tokenInfo *OpenAITokenInfo, newCreds map[string]any) map[string]any {
	merged := MergeCredentials(oldCreds, newCreds)
	if tokenInfo != nil && tokenInfo.ClearSubscriptionExpiresAt && strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "" {
		delete(merged, "subscription_expires_at")
	}
	return merged
}

// enrichTokenInfo 通过 ChatGPT backend-api 补全 tokenInfo 并设置隐私（best-effort）。
// 适用于首次登录或无已有账号上下文的路径。
func (s *OpenAIOAuthService) enrichTokenInfo(ctx context.Context, tokenInfo *OpenAITokenInfo, proxyURL string) {
	s.enrichTokenInfoForAccount(ctx, tokenInfo, proxyURL, nil, "ephemeral:"+uuid.NewString())
}

func (s *OpenAIOAuthService) enrichTokenInfoForAccount(ctx context.Context, tokenInfo *OpenAITokenInfo, proxyURL string, account *Account, scope string) {
	subscriptionChanged := openAISubscriptionIdentityChanged(tokenInfo, account)
	privacyFactory := privacyFactoryForScope(s.scopedPrivacyClientFactory, s.privacyClientFactory, scope)
	if tokenInfo.AccessToken == "" || privacyFactory == nil {
		if subscriptionChanged {
			tokenInfo.ClearSubscriptionExpiresAt = true
		}
		return
	}

	if hasValidUnexpiredOpenAISubscriptionMetadata(tokenInfo, account) {
		if strings.TrimSpace(tokenInfo.PlanType) == "" {
			tokenInfo.PlanType = strings.TrimSpace(account.GetCredential("plan_type"))
		}
		if strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "" {
			tokenInfo.SubscriptionExpiresAt = strings.TrimSpace(account.GetCredential("subscription_expires_at"))
		}
		if strings.TrimSpace(tokenInfo.Email) == "" {
			tokenInfo.Email = strings.TrimSpace(account.GetCredential("email"))
		}
	} else {
		// 从 access_token JWT 中提取 orgID（poid），用于匹配正确的账号
		orgID := tokenInfo.OrganizationID
		if orgID == "" {
			if atClaims, err := openai.DecodeIDToken(tokenInfo.AccessToken); err == nil && atClaims.OpenAIAuth != nil {
				orgID = atClaims.OpenAIAuth.POID
			}
		}
		// accounts/check 命中的记录不属于个人账号时，必须改用个人订阅端点拿到期时间，
		// 否则会把 workspace 权益的 expires_at 当成个人订阅到期日展示。
		forcePersonalSubscriptionLookup := false
		if info := fetchChatGPTAccountInfo(ctx, privacyFactory, tokenInfo.AccessToken, proxyURL, orgID); info != nil {
			appliedAccountInfoPlanType := shouldApplyChatGPTAccountInfoPlanType(tokenInfo.PlanType, info.PlanType)
			if appliedAccountInfoPlanType {
				tokenInfo.PlanType = info.PlanType
			}
			if info.SubscriptionExpiresAt != "" {
				if appliedAccountInfoPlanType || chatGPTAccountInfoBelongsToTokenAccount(tokenInfo, info) {
					tokenInfo.SubscriptionExpiresAt = info.SubscriptionExpiresAt
				} else {
					forcePersonalSubscriptionLookup = true
				}
			}
			if tokenInfo.Email == "" && info.Email != "" {
				tokenInfo.Email = info.Email
			}
		}
		if forcePersonalSubscriptionLookup || strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "" {
			if expiresAt := fetchChatGPTSubscriptionExpiresAt(ctx, privacyFactory, tokenInfo.AccessToken, proxyURL, resolveChatGPTSubscriptionAccountID(tokenInfo, orgID)); expiresAt != "" {
				tokenInfo.SubscriptionExpiresAt = expiresAt
			}
		}
		if openAISubscriptionIdentityChanged(tokenInfo, account) && strings.TrimSpace(tokenInfo.SubscriptionExpiresAt) == "" {
			tokenInfo.ClearSubscriptionExpiresAt = true
		}
	}

	// 已有账号已确认关闭训练（privacy_mode == training_off）时跳过重复 PATCH；
	// 首次登录（account == nil）或尚未确认 training_off 时继续尝试关闭。
	if account != nil && shouldSkipOpenAIPrivacyEnsure(account.Extra) {
		tokenInfo.PrivacyMode = PrivacyModeTrainingOff
		return
	}
	tokenInfo.PrivacyMode = disableOpenAITraining(ctx, privacyFactory, tokenInfo.AccessToken, proxyURL)
}

func shouldApplyChatGPTAccountInfoPlanType(current, candidate string) bool {
	return strings.TrimSpace(candidate) != "" && strings.TrimSpace(current) == ""
}

// chatGPTAccountInfoBelongsToTokenAccount 判断 accounts/check 命中的那条记录是不是
// token 自己的个人 ChatGPT 账号。两侧任一缺 ID 时无法区分，返回 true 保持既有行为。
func chatGPTAccountInfoBelongsToTokenAccount(tokenInfo *OpenAITokenInfo, info *ChatGPTAccountInfo) bool {
	personalID := strings.TrimSpace(tokenInfo.ChatGPTAccountID)
	sourceID := strings.TrimSpace(info.AccountID)
	if personalID == "" || sourceID == "" {
		return true
	}
	return strings.EqualFold(personalID, sourceID)
}

func resolveChatGPTSubscriptionAccountID(tokenInfo *OpenAITokenInfo, orgID string) string {
	for _, candidate := range []string{
		tokenInfo.ChatGPTAccountID,
		tokenInfo.OrganizationID,
		orgID,
	} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// resolveStrictAccountProxyURL resolves the outbound proxy URL for an account.
// If account.ProxyID == nil, it returns ("", nil) (direct egress).
// If account.ProxyID != nil, it requires a valid preloaded Proxy or a successful
// proxyRepo lookup and returns an error instead of silently downgrading to direct egress.
func resolveStrictAccountProxyURL(ctx context.Context, proxyRepo ProxyRepository, account *Account) (string, error) {
	if account == nil || account.ProxyID == nil {
		return "", nil
	}
	if account.Proxy != nil {
		if u := strings.TrimSpace(account.Proxy.URL()); u != "" {
			return u, nil
		}
		return "", infraerrors.Newf(http.StatusBadGateway, "ACCOUNT_PROXY_UNAVAILABLE", "account %d proxy %d has empty URL", account.ID, *account.ProxyID)
	}
	if proxyRepo == nil {
		return "", infraerrors.Newf(http.StatusBadGateway, "ACCOUNT_PROXY_UNAVAILABLE", "account %d requires proxy %d but proxy repository is unavailable", account.ID, *account.ProxyID)
	}
	proxy, err := proxyRepo.GetByID(ctx, *account.ProxyID)
	if err != nil {
		return "", infraerrors.Newf(http.StatusBadGateway, "ACCOUNT_PROXY_UNAVAILABLE", "account %d proxy %d lookup failed: %v", account.ID, *account.ProxyID, err)
	}
	if proxy == nil || strings.TrimSpace(proxy.URL()) == "" {
		return "", infraerrors.Newf(http.StatusBadGateway, "ACCOUNT_PROXY_UNAVAILABLE", "account %d proxy %d not found", account.ID, *account.ProxyID)
	}
	return strings.TrimSpace(proxy.URL()), nil
}

func isOpenAIPrivacyEligible(account *Account) bool {
	if account == nil || account.IsCredentialShadow() {
		return false
	}
	if account.Platform != PlatformOpenAI || account.Type != AccountTypeOAuth {
		return false
	}
	if account.IsOpenAIPersonalAccessToken() || account.IsOpenAIAgentIdentity() {
		return false
	}
	return true
}

// RefreshAccountToken refreshes token for an OpenAI OAuth account
func (s *OpenAIOAuthService) RefreshAccountToken(ctx context.Context, account *Account) (*OpenAITokenInfo, error) {
	if account.Platform != PlatformOpenAI {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_ACCOUNT", "account is not an OpenAI account")
	}
	if account.Type != AccountTypeOAuth {
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_ACCOUNT_TYPE", "account is not an OAuth account")
	}

	proxyURL, err := resolveStrictAccountProxyURL(ctx, s.proxyRepo, account)
	if err != nil {
		return nil, err
	}

	accessToken := account.GetCredential("access_token")
	if account.IsOpenAIPersonalAccessToken() {
		if accessToken == "" {
			return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_CODEX_PAT_REQUIRED", "access token is required")
		}
		scope := ""
		if account.ID > 0 {
			scope = fmt.Sprintf("acct:%d", account.ID)
		}
		return s.validateCodexPersonalAccessTokenWithScope(ctx, accessToken, proxyURL, scope)
	}

	refreshToken := account.GetCredential("refresh_token")
	if refreshToken == "" {
		if accessToken != "" {
			tokenInfo := &OpenAITokenInfo{
				AccessToken:           accessToken,
				RefreshToken:          "",
				IDToken:               account.GetCredential("id_token"),
				ClientID:              account.GetCredential("client_id"),
				Email:                 account.GetCredential("email"),
				ChatGPTAccountID:      account.GetCredential("chatgpt_account_id"),
				ChatGPTUserID:         account.GetCredential("chatgpt_user_id"),
				OrganizationID:        account.GetCredential("organization_id"),
				PlanType:              account.GetCredential("plan_type"),
				SubscriptionExpiresAt: account.GetCredential("subscription_expires_at"),
			}
			if expiresAt := account.GetCredentialAsTime("expires_at"); expiresAt != nil {
				tokenInfo.ExpiresAt = expiresAt.Unix()
				tokenInfo.ExpiresIn = int64(time.Until(*expiresAt).Seconds())
			}
			scope := ""
			if account != nil && account.ID > 0 {
				scope = fmt.Sprintf("acct:%d", account.ID)
			}
			s.enrichTokenInfoForAccount(ctx, tokenInfo, proxyURL, account, scope)
			return tokenInfo, nil
		}
		return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_NO_REFRESH_TOKEN", "no refresh token available")
	}

	clientID := account.GetCredential("client_id")
	return s.refreshTokenWithAccount(ctx, refreshToken, proxyURL, clientID, account)
}

// WithAccountRefreshLock executes fn while holding the shared OpenAI OAuth
// refresh lock so transactional callers (such as scoped admin key refresh)
// acquire the refresh lock before any database row lock.
func (s *OpenAIOAuthService) WithAccountRefreshLock(
	ctx context.Context,
	account *Account,
	fn func(context.Context) (*Account, error),
) (*Account, error) {
	if s == nil || s.refreshAPI == nil || account == nil || account.ID <= 0 ||
		account.Platform != PlatformOpenAI || account.Type != AccountTypeOAuth {
		return fn(ctx)
	}
	executor := NewOpenAITokenRefresher(s, s.accountRepo)
	const maxLockRetries = 4
	wait := 80 * time.Millisecond
	for attemptIdx := 0; attemptIdx <= maxLockRetries; attemptIdx++ {
		res, lockHeld, err := s.refreshAPI.WithRefreshLock(ctx, account, executor, fn)
		if err != nil {
			return nil, err
		}
		if !lockHeld {
			return res, nil
		}
		if attemptIdx == maxLockRetries {
			return nil, infraerrors.Conflict("OPENAI_REFRESH_IN_PROGRESS", "账号正在刷新中，请稍后重试")
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		wait = min(wait*2, 500*time.Millisecond)
	}
	return nil, infraerrors.Conflict("OPENAI_REFRESH_IN_PROGRESS", "账号正在刷新中，请稍后重试")
}

// HasAccountRefreshLock reports whether ctx already holds the OpenAI OAuth
// refresh lock for account.
func (s *OpenAIOAuthService) HasAccountRefreshLock(ctx context.Context, account *Account) bool {
	if s == nil || s.refreshAPI == nil || account == nil || account.ID <= 0 {
		return false
	}
	executor := NewOpenAITokenRefresher(s, s.accountRepo)
	return s.refreshAPI.HasHeldRefreshLock(ctx, account, executor)
}

// RefreshAndSaveAccountToken commits a manual refresh only for the credentials used to obtain it.
// When refreshAPI is configured, it shares the same local + distributed lock and DB reread path as
// background and request-path refreshes so rotating refresh tokens are never submitted concurrently.
func (s *OpenAIOAuthService) RefreshAndSaveAccountToken(ctx context.Context, account *Account) (*Account, error) {
	if s.refreshAPI != nil && account != nil && account.ID > 0 {
		executor := NewOpenAITokenRefresher(s, s.accountRepo)
		const maxLockRetries = 4
		wait := 80 * time.Millisecond
		for attemptIdx := 0; attemptIdx <= maxLockRetries; attemptIdx++ {
			result, err := s.refreshAPI.ForceRefresh(ctx, account, executor)
			if err != nil {
				return nil, err
			}
			if result != nil && result.LockHeld {
				if attemptIdx == maxLockRetries {
					return nil, infraerrors.Conflict("OPENAI_REFRESH_IN_PROGRESS", "账号正在刷新中，请稍后重试")
				}
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				case <-timer.C:
				}
				wait = min(wait*2, 500*time.Millisecond)
				continue
			}
			if result != nil && result.Superseded {
				return nil, infraerrors.Conflict("OPENAI_REFRESH_SUPERSEDED", "账号授权已变更，已保留新凭据")
			}
			current := account
			if result != nil && result.Account != nil {
				current = result.Account
			}
			if result != nil && result.Refreshed && s.cacheInvalidator != nil {
				AfterAccountCommit(ctx, func(committed context.Context) {
					if err := s.cacheInvalidator.InvalidateToken(committed, current); err != nil {
						slog.Warn("openai_refresh_token_cache_invalidation_failed", "account_id", current.ID, "error", err)
					}
				})
			}
			return current, nil
		}
	}

	attempt := snapshotOAuthRefreshAccount(account)
	info, err := s.RefreshAccountToken(ctx, attempt)
	if err != nil {
		return nil, err
	}
	credentials := mergeOpenAIRefreshCredentials(attempt.Credentials, info, s.BuildAccountCredentials(info))
	credentials = NormalizeOpenAIPersonalAccessTokenCredentials(attempt, info, credentials)
	current, applied, err := persistOpenAIRefreshCredentials(ctx, s.accountRepo, attempt, credentials)
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, infraerrors.Conflict("OPENAI_REFRESH_SUPERSEDED", "账号授权已变更，已保留新凭据")
	}
	if s.cacheInvalidator != nil {
		AfterAccountCommit(ctx, func(committed context.Context) {
			if err := s.cacheInvalidator.InvalidateToken(committed, current); err != nil {
				slog.Warn("openai_refresh_token_cache_invalidation_failed", "account_id", current.ID, "error", err)
			}
		})
	}
	return current, nil
}

// BuildAccountCredentials builds credentials from a token response.
func (s *OpenAIOAuthService) BuildAccountCredentials(tokenInfo *OpenAITokenInfo) map[string]any {
	creds := map[string]any{
		"access_token": tokenInfo.AccessToken,
	}
	if tokenInfo.ExpiresAt > 0 {
		creds["expires_at"] = time.Unix(tokenInfo.ExpiresAt, 0).Format(time.RFC3339)
	}
	// 仅在刷新响应返回了新的 refresh_token 时才更新，防止用空值覆盖已有令牌
	if strings.TrimSpace(tokenInfo.RefreshToken) != "" {
		creds["refresh_token"] = tokenInfo.RefreshToken
	}

	if tokenInfo.IDToken != "" {
		creds["id_token"] = tokenInfo.IDToken
	}
	if tokenInfo.Email != "" {
		creds["email"] = tokenInfo.Email
	}
	if tokenInfo.ChatGPTAccountID != "" {
		creds["chatgpt_account_id"] = tokenInfo.ChatGPTAccountID
	}
	if tokenInfo.ChatGPTUserID != "" {
		creds["chatgpt_user_id"] = tokenInfo.ChatGPTUserID
	}
	if tokenInfo.OrganizationID != "" {
		creds["organization_id"] = tokenInfo.OrganizationID
	}
	if tokenInfo.PlanType != "" {
		creds["plan_type"] = tokenInfo.PlanType
	}
	if tokenInfo.SubscriptionExpiresAt != "" {
		creds["subscription_expires_at"] = tokenInfo.SubscriptionExpiresAt
	}
	if strings.TrimSpace(tokenInfo.ClientID) != "" {
		creds["client_id"] = strings.TrimSpace(tokenInfo.ClientID)
	}
	if tokenInfo.AuthMode == OpenAIAuthModePersonalAccessToken {
		creds[openAIAuthModeCredentialKey] = OpenAIAuthModePersonalAccessToken
		creds[openAIAuthModeLegacyCredentialKey] = "personal_access_token"
		creds["token_type"] = "Bearer"
		creds["chatgpt_account_is_fedramp"] = tokenInfo.ChatGPTAccountFedRAMP
	} else if tokenInfo.ChatGPTAccountFedRAMP {
		creds["chatgpt_account_is_fedramp"] = true
	}

	return NormalizeOpenAIPersonalAccessTokenCredentials(nil, tokenInfo, creds)
}

// Stop stops the session store cleanup goroutine
func (s *OpenAIOAuthService) Stop() {
	s.sessionStore.Stop()
}

func normalizeOpenAIOAuthPlatform(platform string) string {
	return openai.OAuthPlatformOpenAI
}
