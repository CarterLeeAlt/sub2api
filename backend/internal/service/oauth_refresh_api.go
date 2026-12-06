package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/google/uuid"
)

// OwnedRefreshLockCache is an optional AccessTokenCache extension that binds
// Redis refresh locks to a unique caller owner token so an expired lock holder
// cannot delete a subsequent holder's lock.
type OwnedRefreshLockCache interface {
	AcquireOwnedRefreshLock(ctx context.Context, cacheKey, owner string, ttl time.Duration) (bool, error)
	ReleaseOwnedRefreshLock(ctx context.Context, cacheKey, owner string) error
}

type heldOAuthRefreshLockContextKey struct{}

type heldOAuthRefreshLock struct {
	cacheKey        string
	upstreamCtx     context.Context
	baselineAccount *Account
}

func withHeldOAuthRefreshLock(ctx context.Context, cacheKey string, upstreamCtx context.Context, baseline *Account) context.Context {
	if ctx == nil || strings.TrimSpace(cacheKey) == "" {
		return ctx
	}
	return context.WithValue(ctx, heldOAuthRefreshLockContextKey{}, &heldOAuthRefreshLock{
		cacheKey:        cacheKey,
		upstreamCtx:     upstreamCtx,
		baselineAccount: baseline,
	})
}

func heldOAuthRefreshLockFromContext(ctx context.Context, cacheKey string) (*heldOAuthRefreshLock, bool) {
	if ctx == nil || strings.TrimSpace(cacheKey) == "" {
		return nil, false
	}
	held, ok := ctx.Value(heldOAuthRefreshLockContextKey{}).(*heldOAuthRefreshLock)
	if !ok || held == nil || held.cacheKey != cacheKey {
		return nil, false
	}
	return held, true
}

func isHeldOAuthRefreshLock(ctx context.Context, cacheKey string) bool {
	_, ok := heldOAuthRefreshLockFromContext(ctx, cacheKey)
	return ok
}

// OAuthRefreshExecutor 各平台实现的 OAuth 刷新执行器
// TokenRefresher 接口的超集：增加了 CacheKey 方法用于分布式锁
type OAuthRefreshExecutor interface {
	TokenRefresher

	// CacheKey 返回用于分布式锁的缓存键（与 TokenProvider 使用的一致）
	CacheKey(account *Account) string
}

// GrokOAuthRefreshSuccessRepository is the persistence boundary for a
// provider-issued Grok credential rotation. Implementations must compare the
// complete credential document and proxy used by the upstream attempt, and
// atomically publish scheduler invalidation with a successful update.
type GrokOAuthRefreshSuccessRepository interface {
	UpdateGrokOAuthCredentialsIfUnchanged(
		ctx context.Context,
		id int64,
		expectedCredentials map[string]any,
		expectedProxyID *int64,
		credentials map[string]any,
	) (bool, error)
}

type OpenAIOAuthRefreshSuccessRepository interface {
	UpdateOpenAIOAuthCredentialsIfUnchanged(ctx context.Context, id int64, expectedCredentials map[string]any, expectedProxyID *int64, credentials map[string]any) (bool, error)
}

const (
	defaultRefreshLockTTL                   = 60 * time.Second
	defaultRefreshLockReleaseTimeout        = 2 * time.Second
	defaultRefreshPostPersistCleanupTimeout = 2 * time.Second
	defaultOpenAIRefreshPersistTimeout      = 10 * time.Second
	// Repository snapshot propagation uses its own detached timeout after CAS.
	defaultRefreshRepositorySyncTimeout = 2 * time.Second
)

var (
	errOAuthRefreshAccountRereadFailed = errors.New("oauth refresh account reread failed")
	errOAuthRefreshAccountStateChanged = errors.New("oauth refresh account state changed")
	errOAuthRefreshCredentialPersist   = errors.New("oauth refresh credential persistence failed")
)

type oauthRefreshRequestPathKey struct{}

func withOAuthRefreshRequestPath(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauthRefreshRequestPathKey{}, true)
}

func isOAuthRefreshRequestPath(ctx context.Context) bool {
	requestPath, _ := ctx.Value(oauthRefreshRequestPathKey{}).(bool)
	return requestPath
}

type contextMutex struct {
	token chan struct{}
}

// Keep the request-path credential mutation lock API introduced by #4212
// while sharing the context-aware mutex implementation used by pool refresh.
type oauthRefreshLocalLock = contextMutex

func newOAuthRefreshLocalLock() *oauthRefreshLocalLock {
	return newContextMutex()
}

type oauthRefreshStateUnavailableError struct {
	err error
}

func (e *oauthRefreshStateUnavailableError) Error() string {
	return "OAuth refresh account state is unavailable"
}

func (e *oauthRefreshStateUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func newContextMutex() *contextMutex {
	return &contextMutex{token: make(chan struct{}, 1)}
}

func (m *contextMutex) Lock(ctx context.Context) error {
	select {
	case m.token <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *contextMutex) Unlock() {
	<-m.token
}

// OAuthRefreshResult 统一刷新结果
type OAuthRefreshResult struct {
	Refreshed                bool           // 实际执行了刷新
	Superseded               bool           // 凭据在持久化 CAS 时已被其他授权覆盖
	ClearedTempUnschedulable bool           // 持久化事务清除了匹配 auth_refresh_required 的临时停调度
	NewCredentials           map[string]any // 刷新后的 credentials（nil 表示未刷新）
	Account                  *Account       // 成功时为最新 account；刷新错误时为实际尝试的凭据快照
	LockHeld                 bool           // 锁被其他 worker 持有（未执行刷新）
}

func snapshotOAuthRefreshAccount(account *Account) *Account {
	if account == nil {
		return nil
	}
	snapshot := *account
	snapshot.Credentials = shallowCopyMap(account.Credentials)
	if account.ProxyID != nil {
		proxyID := *account.ProxyID
		snapshot.ProxyID = &proxyID
	}
	return &snapshot
}

func oauthCredentialsRotatedWhileWaiting(before, fresh *Account) bool {
	if before == nil || fresh == nil {
		return false
	}
	beforeRT := strings.TrimSpace(before.GetOpenAIRefreshToken())
	freshRT := strings.TrimSpace(fresh.GetOpenAIRefreshToken())
	if beforeRT != freshRT {
		return true
	}
	beforeAT := strings.TrimSpace(before.GetOpenAIAccessToken())
	freshAT := strings.TrimSpace(fresh.GetOpenAIAccessToken())
	return beforeAT != freshAT
}

func sameOpenAIOAuthOwner(before, fresh *Account) bool {
	if before == nil || fresh == nil {
		return false
	}
	if before.Platform != fresh.Platform || before.Type != fresh.Type {
		return false
	}
	if before.IsOpenAIPersonalAccessToken() != fresh.IsOpenAIPersonalAccessToken() ||
		before.IsOpenAIAgentIdentity() != fresh.IsOpenAIAgentIdentity() {
		return false
	}
	firstNonEmpty := func(values ...string) string {
		for _, v := range values {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
		return ""
	}
	beforeSub, beforeJWTUser, beforeJWTAcct := extractOpenAIWSJWTOwnerClaims(before.GetOpenAIAccessToken())
	freshSub, freshJWTUser, freshJWTAcct := extractOpenAIWSJWTOwnerClaims(fresh.GetOpenAIAccessToken())

	type identityPair struct {
		left          string
		right         string
		caseSensitive bool
		userPrincipal bool
	}
	pairs := []identityPair{
		{left: beforeSub, right: freshSub, caseSensitive: true, userPrincipal: true},
		{
			left:          firstNonEmpty(beforeJWTUser, before.GetCredential("chatgpt_user_id")),
			right:         firstNonEmpty(freshJWTUser, fresh.GetCredential("chatgpt_user_id")),
			caseSensitive: true,
			userPrincipal: true,
		},
		{
			left:          firstNonEmpty(beforeJWTAcct, before.GetCredential("chatgpt_account_id")),
			right:         firstNonEmpty(freshJWTAcct, fresh.GetCredential("chatgpt_account_id")),
			caseSensitive: false,
		},
		{
			left:          strings.TrimSpace(before.GetCredential("organization_id")),
			right:         strings.TrimSpace(fresh.GetCredential("organization_id")),
			caseSensitive: false,
		},
		{
			left:          strings.TrimSpace(before.GetCredential("email")),
			right:         strings.TrimSpace(fresh.GetCredential("email")),
			caseSensitive: false,
		},
	}

	matchedUserPrincipal := false
	for _, pair := range pairs {
		if pair.left == "" || pair.right == "" {
			continue
		}
		equal := pair.left == pair.right
		if !pair.caseSensitive {
			equal = strings.EqualFold(pair.left, pair.right)
		}
		if !equal {
			return false
		}
		if pair.userPrincipal {
			matchedUserPrincipal = true
		}
	}
	// Shared workspace, org, or email alone cannot prove the same user principal.
	// Require at least one matching user principal (JWT sub or chatgpt_user_id).
	return matchedUserPrincipal
}

// OAuthRefreshAPI 统一的 OAuth Token 刷新入口
// 封装分布式锁、进程内互斥锁、DB 重读、已刷新检查、竞争恢复等通用逻辑
type OAuthRefreshAPI struct {
	accountRepo AccountRepository
	tokenCache  AccessTokenCache // 可选，nil = 无分布式锁
	lockTTL     time.Duration
	localLocks  sync.Map // key: cacheKey string -> value: *contextMutex
}

// NewOAuthRefreshAPI 创建统一刷新 API
// 可选传入 lockTTL 覆盖默认的 60s 分布式锁 TTL
func NewOAuthRefreshAPI(accountRepo AccountRepository, tokenCache AccessTokenCache, lockTTL ...time.Duration) *OAuthRefreshAPI {
	ttl := defaultRefreshLockTTL
	if len(lockTTL) > 0 && lockTTL[0] > 0 {
		ttl = lockTTL[0]
	}
	return &OAuthRefreshAPI{
		accountRepo: accountRepo,
		tokenCache:  tokenCache,
		lockTTL:     ttl,
	}
}

// getLocalLock 返回指定 cacheKey 的进程内互斥锁
func (api *OAuthRefreshAPI) getLocalLock(cacheKey string) *contextMutex {
	actual, _ := api.localLocks.LoadOrStore(cacheKey, newContextMutex())
	mu, ok := actual.(*contextMutex)
	if !ok {
		mu = newContextMutex()
		api.localLocks.Store(cacheKey, mu)
	}
	return mu
}

// RefreshIfNeeded 在分布式锁保护下按需刷新 OAuth token
//
// 流程:
//  1. 获取分布式锁
//  2. 从 DB 重读最新 account（防止使用过时的 refresh_token）
//  3. 二次检查是否仍需刷新
//  4. 调用 executor.Refresh() 执行平台特定刷新逻辑
//  5. 设置 _token_version + 更新 DB
//  6. 释放锁
func (api *OAuthRefreshAPI) RefreshIfNeeded(
	ctx context.Context,
	account *Account,
	executor OAuthRefreshExecutor,
	refreshWindow time.Duration,
) (*OAuthRefreshResult, error) {
	return api.refreshWithOptions(ctx, account, executor, refreshWindow, false)
}

// ForceRefresh runs a forced/manual refresh under the same local + distributed lock
// as RefreshIfNeeded so manual, background, and request-path refreshes never submit
// the same rotating refresh token concurrently.
func (api *OAuthRefreshAPI) ForceRefresh(
	ctx context.Context,
	account *Account,
	executor OAuthRefreshExecutor,
) (*OAuthRefreshResult, error) {
	return api.refreshWithOptions(ctx, account, executor, 0, true)
}

// WithRefreshLock acquires the same local + distributed refresh lock used by
// RefreshIfNeeded/ForceRefresh around fn so callers that need a DB transaction
// (e.g. scoped admin key writes) preserve the canonical lock order:
// refresh lock -> DB row lock -> commit -> cache invalidation -> unlock.
//
// The context passed to fn is decoupled from request cancellation and the
// shorter upstream refresh budget (bounded strictly within the lock lease) so
// an outer SQL transaction cannot be rolled back mid-commit after upstream has
// already rotated a single-use refresh token. Upstream refresh calls inside
// ForceRefresh still observe the cancellable upstreamCtx stored on the lock.
func (api *OAuthRefreshAPI) WithRefreshLock(
	ctx context.Context,
	account *Account,
	executor OAuthRefreshExecutor,
	fn func(context.Context) (*Account, error),
) (*Account, bool, error) {
	if api == nil || account == nil || executor == nil {
		res, err := fn(ctx)
		return res, false, err
	}
	cacheKey := executor.CacheKey(account)
	release, lockHeld, lockCtx, err := api.acquireRefreshLocks(ctx, account, cacheKey)
	if err != nil {
		return nil, false, err
	}
	if lockHeld {
		return nil, true, nil
	}
	defer release()
	if ctxErr := lockCtx.Err(); ctxErr != nil {
		return nil, false, ctxErr
	}
	persistReserve := defaultOpenAIRefreshPersistTimeout + defaultRefreshRepositorySyncTimeout + defaultRefreshPostPersistCleanupTimeout
	txLeaseTimeout := persistReserve + 30*time.Second
	if api.lockTTL > 0 {
		if remaining := api.lockTTL - defaultRefreshLockReleaseTimeout - maxTokenRefreshLockSafetyMargin; remaining > 0 {
			txLeaseTimeout = remaining
		} else {
			txLeaseTimeout = api.lockTTL
		}
	}
	if txLeaseTimeout <= persistReserve {
		return nil, false, &providerConfigurationRefreshError{err: errors.New("OpenAI OAuth refresh lock lease is too short for transactional credential persistence")}
	}
	// Derive both the outer transaction deadline and the shorter upstream refresh
	// deadline from the same instant so Redis-acquired and single-instance degraded
	// lock branches always reserve the full persist/commit window before tx expiry.
	txDeadline := time.Now().Add(txLeaseTimeout)
	upstreamDeadline := txDeadline.Add(-persistReserve)
	txCtx, cancelTx := context.WithDeadline(context.WithoutCancel(ctx), txDeadline)
	defer cancelTx()
	upstreamCtx, cancelUpstream := context.WithDeadline(lockCtx, upstreamDeadline)
	defer cancelUpstream()
	res, err := fn(withHeldOAuthRefreshLock(txCtx, cacheKey, upstreamCtx, snapshotOAuthRefreshAccount(account)))
	return res, false, err
}

// HasHeldRefreshLock reports whether ctx already holds the refresh lock for account.
func (api *OAuthRefreshAPI) HasHeldRefreshLock(ctx context.Context, account *Account, executor OAuthRefreshExecutor) bool {
	if api == nil || account == nil || executor == nil {
		return false
	}
	return isHeldOAuthRefreshLock(ctx, executor.CacheKey(account))
}

func (api *OAuthRefreshAPI) acquireRefreshLocks(
	ctx context.Context,
	account *Account,
	cacheKey string,
) (release func(), lockHeld bool, lockedCtx context.Context, err error) {
	localMu := api.getLocalLock(cacheKey)
	if err := localMu.Lock(ctx); err != nil {
		return nil, false, ctx, fmt.Errorf("oauth refresh local lock: %w", err)
	}

	var distOwner string
	distAcquired := false
	var cancelBudget context.CancelFunc
	lockedCtx = ctx

	if api.tokenCache != nil {
		var acquired bool
		var lockErr error
		if ownedCache, ok := api.tokenCache.(OwnedRefreshLockCache); ok {
			distOwner = uuid.NewString()
			acquired, lockErr = ownedCache.AcquireOwnedRefreshLock(ctx, cacheKey, distOwner, api.lockTTL)
		} else {
			acquired, lockErr = api.tokenCache.AcquireRefreshLock(ctx, cacheKey, api.lockTTL)
		}
		if lockErr != nil {
			slog.Warn("oauth_refresh_lock_failed_degraded",
				"account_id", account.ID,
				"cache_key", cacheKey,
				"error", lockErr,
			)
		} else if !acquired {
			localMu.Unlock()
			return nil, true, ctx, nil
		} else {
			distAcquired = true
			if account.Platform == PlatformOpenAI && account.Type == AccountTypeOAuth {
				budget := api.lockTTL - defaultOpenAIRefreshPersistTimeout - defaultRefreshRepositorySyncTimeout - defaultRefreshPostPersistCleanupTimeout - defaultRefreshLockReleaseTimeout - maxTokenRefreshLockSafetyMargin
				if budget <= 0 {
					api.releaseRefreshLock(ctx, cacheKey, distOwner)
					localMu.Unlock()
					return nil, false, ctx, &providerConfigurationRefreshError{err: errors.New("OpenAI OAuth refresh lock lease is too short for credential persistence")}
				}
				lockedCtx, cancelBudget = context.WithTimeout(ctx, budget)
			}
		}
	}

	release = func() {
		if cancelBudget != nil {
			cancelBudget()
		}
		if distAcquired {
			api.releaseRefreshLock(ctx, cacheKey, distOwner)
		}
		localMu.Unlock()
	}
	return release, false, lockedCtx, nil
}

func (api *OAuthRefreshAPI) refreshWithOptions(
	ctx context.Context,
	account *Account,
	executor OAuthRefreshExecutor,
	refreshWindow time.Duration,
	force bool,
) (*OAuthRefreshResult, error) {
	if api == nil || api.accountRepo == nil {
		return nil, errors.New("oauth refresh account repository is not configured")
	}
	if account == nil {
		return nil, errors.New("oauth refresh account is nil")
	}
	if executor == nil {
		return nil, errors.New("oauth refresh executor is nil")
	}
	requestPath := isOAuthRefreshRequestPath(ctx)
	cacheKey := executor.CacheKey(account)

	// 0 & 1. 获取进程内互斥锁与分布式锁（若外层已持有同一把锁则直接沿用，保证锁顺序一致）
	upstreamCtx := ctx
	baselineAccount := account
	if held, ok := heldOAuthRefreshLockFromContext(ctx, cacheKey); ok {
		if held.upstreamCtx != nil {
			upstreamCtx = held.upstreamCtx
			if isForceOpenAISubscriptionSync(ctx) {
				upstreamCtx = WithForceOpenAISubscriptionSync(upstreamCtx)
			}
		}
		if held.baselineAccount != nil {
			baselineAccount = held.baselineAccount
		}
	} else {
		release, lockHeld, lockedCtx, lockErr := api.acquireRefreshLocks(ctx, account, cacheKey)
		if lockErr != nil {
			return nil, lockErr
		}
		if lockHeld {
			return &OAuthRefreshResult{LockHeld: true}, nil
		}
		defer release()
		ctx = lockedCtx
		upstreamCtx = lockedCtx
	}
	if ctxErr := upstreamCtx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	// 2. 从 DB 重读最新 account（锁保护下，确保使用最新的 refresh_token）
	freshAccount, err := api.accountRepo.GetByID(ctx, account.ID)
	if err != nil {
		if requestPath {
			return nil, fmt.Errorf("%w: %v", errOAuthRefreshAccountRereadFailed, err)
		}
		return nil, &oauthRefreshStateUnavailableError{err: err}
	}
	if freshAccount == nil {
		if requestPath {
			return nil, fmt.Errorf("%w: account not found", errOAuthRefreshAccountStateChanged)
		}
		return nil, &oauthRefreshStateUnavailableError{err: fmt.Errorf("account not found")}
	}
	if freshAccount.ID != account.ID {
		return nil, fmt.Errorf("%w: account identity mismatch", errOAuthRefreshAccountRereadFailed)
	}
	if !force && !freshAccount.IsActive() {
		if requestPath {
			return nil, fmt.Errorf("%w: account is not active", errOAuthRefreshAccountStateChanged)
		}
		return &OAuthRefreshResult{Account: freshAccount}, nil
	}
	if requestPath && freshAccount.Platform == PlatformGrok {
		if eligibilityErr := grokOAuthRequestAccountEligibilityError(freshAccount); eligibilityErr != nil {
			return nil, withGrokCredentialFailureSnapshot(eligibilityErr, freshAccount)
		}
	}
	if !executor.CanRefresh(freshAccount) {
		if force {
			if baselineAccount != nil && baselineAccount.Platform == PlatformOpenAI && baselineAccount.Type == AccountTypeOAuth &&
				executor.CanRefresh(baselineAccount) && !sameOpenAIOAuthOwner(baselineAccount, freshAccount) {
				return &OAuthRefreshResult{Superseded: true, Account: freshAccount}, nil
			}
			return nil, infraerrors.New(http.StatusBadRequest, "OPENAI_OAUTH_INVALID_ACCOUNT_TYPE", "account is not refreshable")
		}
		if requestPath && freshAccount.IsGrokOAuth() && strings.TrimSpace(freshAccount.GetGrokRefreshToken()) == "" {
			return nil, withGrokCredentialFailureSnapshot(errGrokOAuthRefreshTokenMissing, freshAccount)
		}
		if requestPath {
			return nil, fmt.Errorf("%w: account is no longer refreshable", errOAuthRefreshAccountStateChanged)
		}
		return &OAuthRefreshResult{Account: freshAccount}, nil
	}

	// 3. 二次检查是否仍需刷新（另一条路径可能已刷新）
	if force {
		if freshAccount.Platform == PlatformOpenAI && freshAccount.Type == AccountTypeOAuth {
			if baselineAccount != nil &&
				(baselineAccount.IsOpenAIPersonalAccessToken() != freshAccount.IsOpenAIPersonalAccessToken() ||
					baselineAccount.IsOpenAIAgentIdentity() != freshAccount.IsOpenAIAgentIdentity()) {
				return &OAuthRefreshResult{Superseded: true, Account: freshAccount}, nil
			}
			if oauthCredentialsRotatedWhileWaiting(baselineAccount, freshAccount) {
				if !sameOpenAIOAuthOwner(baselineAccount, freshAccount) {
					return &OAuthRefreshResult{Superseded: true, Account: freshAccount}, nil
				}
				return &OAuthRefreshResult{Account: freshAccount}, nil
			}
		}
	} else if !executor.NeedsRefresh(freshAccount, refreshWindow) {
		return &OAuthRefreshResult{
			Account: freshAccount,
		}, nil
	}

	// 4. 执行平台特定刷新逻辑
	attemptedAccount := snapshotOAuthRefreshAccount(freshAccount)
	newCredentials, refreshErr := executor.Refresh(upstreamCtx, freshAccount)
	if refreshErr == nil && (hasOpenAIRefreshCredentials(attemptedAccount, newCredentials) || (force && attemptedAccount.Platform == PlatformOpenAI && attemptedAccount.Type == AccountTypeOAuth && !attemptedAccount.IsCredentialShadow() && newCredentials != nil)) {
		// The upstream rotation is irreversible. Cancellation of optional
		// enrichment must not discard its result or cause an old-token retry.
		durableAccount, applied, persistErr := persistOpenAIRefreshCredentials(ctx, api.accountRepo, attemptedAccount, newCredentials)
		if applied && api.tokenCache != nil {
			AfterAccountCommit(ctx, func(committed context.Context) {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(committed), defaultRefreshPostPersistCleanupTimeout)
				defer cancel()
				if err := api.tokenCache.DeleteAccessToken(cleanupCtx, cacheKey); err != nil {
					slog.Warn("oauth_refresh_post_persist_cache_delete_failed", "account_id", account.ID, "error", err)
				}
			})
		}
		if persistErr != nil {
			return nil, persistErr
		}
		clearedTempUnsched := applied && attemptedAccount.TempUnschedulableUntil != nil &&
			durableAccount != nil && durableAccount.TempUnschedulableUntil == nil
		result := &OAuthRefreshResult{
			Refreshed:                applied,
			Superseded:               !applied,
			ClearedTempUnschedulable: clearedTempUnsched,
			Account:                  durableAccount,
		}
		if applied {
			result.NewCredentials = newCredentials
		}
		return result, nil
	}
	if ctxErr := upstreamCtx.Err(); ctxErr != nil {
		// A provider implementation may ignore cancellation and return late
		// credentials. Never persist them after the attempt/cycle boundary.
		return nil, ctxErr
	}
	if refreshErr != nil {
		// 竞争恢复：invalid_grant 可能是另一个 worker 已消费了旧 refresh_token
		// 重新读取 DB，如果 refresh_token 已更新则说明是竞争，返回成功；
		// 若所有者已变更（并发重授权），标记 Superseded 而非静默成功。
		if isInvalidGrantError(refreshErr) {
			if recoveredAccount, recovered := api.tryRecoverFromRefreshRace(ctx, freshAccount); recovered {
				if freshAccount.Platform == PlatformOpenAI && freshAccount.Type == AccountTypeOAuth &&
					!sameOpenAIOAuthOwner(freshAccount, recoveredAccount) {
					return &OAuthRefreshResult{
						Superseded: true,
						Account:    recoveredAccount,
					}, nil
				}
				if requestPath && recoveredAccount.Platform == PlatformGrok {
					if eligibilityErr := grokOAuthRequestAccountEligibilityError(recoveredAccount); eligibilityErr != nil {
						return nil, withGrokCredentialFailureSnapshot(eligibilityErr, recoveredAccount)
					}
				}
				slog.Info("oauth_refresh_race_recovered",
					"account_id", freshAccount.ID,
					"platform", freshAccount.Platform,
				)
				return &OAuthRefreshResult{
					Account: recoveredAccount,
				}, nil
			}
		}
		// Preserve the exact account snapshot used by the failed upstream call.
		// Callers can then conditionally mutate only that credential version and
		// avoid quarantining a concurrently reauthorized account.
		result := &OAuthRefreshResult{Account: attemptedAccount}
		if requestPath && attemptedAccount.Platform == PlatformGrok {
			return result, withGrokCredentialFailureSnapshot(refreshErr, attemptedAccount)
		}
		return result, refreshErr
	}

	// 5. 设置版本号 + 更新 DB
	clearedTempUnsched := false
	if newCredentials != nil {
		newCredentials["_token_version"] = time.Now().UnixMilli()
		if freshAccount.IsGrokOAuth() {
			conditionalRepo, ok := api.accountRepo.(GrokOAuthRefreshSuccessRepository)
			if !ok {
				return nil, &providerConfigurationRefreshError{
					err: fmt.Errorf("grok OAuth refresh success CAS repository is not configured"),
				}
			}
			applied, updateErr := conditionalRepo.UpdateGrokOAuthCredentialsIfUnchanged(
				ctx,
				freshAccount.ID,
				attemptedAccount.Credentials,
				attemptedAccount.ProxyID,
				newCredentials,
			)
			if updateErr != nil {
				slog.Error("oauth_refresh_update_failed",
					"account_id", freshAccount.ID,
					"platform", freshAccount.Platform,
					"error", updateErr,
				)
				// The provider may have rotated and consumed the refresh token.
				// Retrying after an ambiguous local persistence result can turn a
				// healthy account into invalid_grant, so contain this provider cycle.
				return nil, &providerCycleContainmentRefreshError{
					err: fmt.Errorf("OAuth refresh succeeded but credential persistence failed: %w", updateErr),
				}
			}
			if !applied {
				currentAccount, readErr := api.accountRepo.GetByID(ctx, freshAccount.ID)
				if readErr != nil || currentAccount == nil {
					if readErr == nil {
						readErr = fmt.Errorf("account not found after Grok OAuth success CAS miss")
					}
					return nil, &providerCycleContainmentRefreshError{
						err: fmt.Errorf("grok OAuth success CAS lost and current state is unavailable: %w", readErr),
					}
				}
				slog.Info("oauth_refresh_success_cas_skipped_stale_credentials",
					"account_id", freshAccount.ID,
					"platform", freshAccount.Platform,
				)
				return &OAuthRefreshResult{Account: currentAccount}, nil
			}
			durableAccount, readErr := api.loadGrokDurableAccountAfterPersist(ctx, cacheKey, freshAccount.ID)
			if readErr != nil || durableAccount == nil {
				if readErr == nil {
					readErr = fmt.Errorf("account not found after Grok OAuth success CAS")
				}
				return nil, &providerCycleContainmentRefreshError{
					err: fmt.Errorf("grok OAuth success persisted but durable account state is unavailable: %w", readErr),
				}
			}
			// The CAS changes credentials only. A concurrent admin or scheduler
			// mutation may have changed status, schedulability, or cooldown fields
			// while the provider call was in flight. Return the durable row so
			// post-refresh cache publication cannot restore that stale snapshot.
			freshAccount = durableAccount
		} else if usesConditionalOAuthState(attemptedAccount) {
			store, ok := api.accountRepo.(OAuthCredentialRepository)
			if !ok {
				return nil, &providerConfigurationRefreshError{err: fmt.Errorf("OAuth conditional credential repository is not configured")}
			}
			applied, err := store.UpdateOAuthCredentialsIfUnchanged(ctx, attemptedAccount, newCredentials)
			if err != nil {
				return nil, &providerCycleContainmentRefreshError{err: fmt.Errorf("OAuth rotation persistence failed: %w", err)}
			}
			current, err := api.loadGrokDurableAccountAfterPersist(ctx, cacheKey, attemptedAccount.ID)
			if err != nil || current == nil {
				return nil, &providerCycleContainmentRefreshError{err: fmt.Errorf("OAuth post-rotation state unavailable: %v", err)}
			}
			if !applied {
				return &OAuthRefreshResult{Superseded: true, Account: current}, nil
			}
			clearedTempUnsched = attemptedAccount.TempUnschedulableUntil != nil && current.TempUnschedulableUntil == nil
			freshAccount = current
		} else if updateErr := persistAccountCredentials(ctx, api.accountRepo, freshAccount, newCredentials); updateErr != nil {
			slog.Error("oauth_refresh_update_failed",
				"account_id", freshAccount.ID,
				"error", updateErr,
			)
			return nil, fmt.Errorf("%w: %v", errOAuthRefreshCredentialPersist, updateErr)
		}
	}

	if requestPath && freshAccount.Platform == PlatformGrok {
		if eligibilityErr := grokOAuthRequestAccountEligibilityError(freshAccount); eligibilityErr != nil {
			return nil, withGrokCredentialFailureSnapshot(eligibilityErr, freshAccount)
		}
	}

	return &OAuthRefreshResult{
		Refreshed:                true,
		ClearedTempUnschedulable: clearedTempUnsched,
		NewCredentials:           newCredentials,
		Account:                  freshAccount,
	}, nil
}

func hasOpenAIRefreshCredentials(account *Account, credentials map[string]any) bool {
	if account == nil || account.Platform != PlatformOpenAI || account.Type != AccountTypeOAuth ||
		account.IsCredentialShadow() || account.IsOpenAIPersonalAccessToken() {
		return false
	}
	accessToken, _ := credentials["access_token"].(string)
	refreshToken, _ := credentials["refresh_token"].(string)
	return strings.TrimSpace(accessToken) != "" && strings.TrimSpace(refreshToken) != ""
}

func persistOpenAIRefreshCredentials(parent context.Context, repo AccountRepository, attempted *Account, credentials map[string]any) (*Account, bool, error) {
	conditionalRepo, ok := repo.(OpenAIOAuthRefreshSuccessRepository)
	if !ok {
		return nil, false, &providerConfigurationRefreshError{err: errors.New("OpenAI OAuth refresh success CAS repository is not configured")}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), defaultOpenAIRefreshPersistTimeout)
	defer cancel()
	credentials["_token_version"] = time.Now().UnixMilli()
	expected := attempted
	replacement := credentials
	for saveAttempt := 0; saveAttempt < 3; saveAttempt++ {
		applied, err := conditionalRepo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, attempted.ID, expected.Credentials, expected.ProxyID, replacement)
		if err != nil {
			return nil, false, &providerCycleContainmentRefreshError{err: fmt.Errorf("%w: %v", errOAuthRefreshCredentialPersist, err)}
		}
		// Read the durable row rather than publishing the pre-refresh scheduling
		// snapshot; an administrator may have changed the account while we waited.
		current, err := repo.GetByID(ctx, attempted.ID)
		if err != nil || current == nil || current.ID != attempted.ID {
			return nil, applied, &providerCycleContainmentRefreshError{err: fmt.Errorf("%w: durable account unavailable after OpenAI refresh", errOAuthRefreshCredentialPersist)}
		}
		if applied {
			return current, true, nil
		}
		if current.Platform != PlatformOpenAI || current.Type != AccountTypeOAuth ||
			current.IsCredentialShadow() ||
			!reflect.DeepEqual(OAuthCredentialIdentity(current.Credentials), OAuthCredentialIdentity(attempted.Credentials)) {
			return current, false, nil
		}
		// A proxy or non-token setting edit must not discard a completed rotation.
		// Reapply only this refresh's credential changes to the newest snapshot.
		expected = snapshotOAuthRefreshAccount(current)
		replacement = shallowCopyMap(current.Credentials)
		// A rebase must not turn an unchanged check time into a new observation
		// or attach a failure to a schedule it never observed; a subject switch
		// must never preserve the prior workspace/user's subscription metadata.
		subjectChanged := OpenAIAccountSubjectChanged(attempted.Credentials, credentials)
		checkedAt := (&Account{Credentials: credentials}).GetCredential("subscription_checked_at")
		preserveSubscription := !subjectChanged &&
			(!validOpenAISubscriptionTime(checkedAt) || checkedAt == attempted.GetCredential("subscription_checked_at")) &&
			!reflect.DeepEqual(current.Credentials["subscription_next_check_at"], attempted.Credentials["subscription_next_check_at"])
		for key, value := range credentials {
			if IsOpenAISubscriptionCredentialKey(key) {
				if !preserveSubscription {
					replacement[key] = value
				}
				continue
			}
			previous, exists := attempted.Credentials[key]
			if !exists || !reflect.DeepEqual(previous, value) {
				replacement[key] = value
			}
		}
		for key := range attempted.Credentials {
			if IsOpenAISubscriptionCredentialKey(key) {
				continue
			}
			if _, exists := credentials[key]; !exists {
				delete(replacement, key)
			}
		}
		if !preserveSubscription {
			for _, key := range OpenAISubscriptionCredentialKeys() {
				if _, exists := credentials[key]; !exists {
					delete(replacement, key)
				}
			}
		}
	}
	return nil, false, &providerCycleContainmentRefreshError{err: fmt.Errorf("%w: OpenAI credentials changed repeatedly during persistence", errOAuthRefreshCredentialPersist)}
}

func (api *OAuthRefreshAPI) releaseRefreshLock(parent context.Context, cacheKey, owner string) {
	cleanupParent := context.Background()
	if parent != nil {
		cleanupParent = context.WithoutCancel(parent)
	}
	ctx, cancel := context.WithTimeout(cleanupParent, defaultRefreshLockReleaseTimeout)
	defer cancel()
	var err error
	if owner != "" {
		if ownedCache, ok := api.tokenCache.(OwnedRefreshLockCache); ok {
			err = ownedCache.ReleaseOwnedRefreshLock(ctx, cacheKey, owner)
		} else {
			err = api.tokenCache.ReleaseRefreshLock(ctx, cacheKey)
		}
	} else {
		err = api.tokenCache.ReleaseRefreshLock(ctx, cacheKey)
	}
	if err != nil {
		slog.Warn("oauth_refresh_lock_release_failed", "cache_key", cacheKey, "error", err)
	}
}

func (api *OAuthRefreshAPI) loadGrokDurableAccountAfterPersist(parent context.Context, cacheKey string, accountID int64) (*Account, error) {
	cleanupParent := context.Background()
	if parent != nil {
		cleanupParent = context.WithoutCancel(parent)
	}
	ctx, cancel := context.WithTimeout(cleanupParent, defaultRefreshPostPersistCleanupTimeout)
	defer cancel()

	// A successful rotation can revoke the access token still cached from the
	// pre-rotation credential document. Trigger deletion at the commit boundary,
	// even if the attempt/parent context was canceled immediately after CAS.
	if api.tokenCache != nil {
		if err := api.tokenCache.DeleteAccessToken(ctx, cacheKey); err != nil {
			slog.Warn("oauth_refresh_post_persist_cache_delete_failed",
				"account_id", accountID,
				"cache_key", cacheKey,
				"error", err,
			)
		}
	}

	return api.accountRepo.GetByID(ctx, accountID)
}

// isInvalidGrantError 检查错误是否为 invalid_grant
func isInvalidGrantError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "invalid_grant")
}

// tryRecoverFromRefreshRace 在 invalid_grant 错误后尝试竞争恢复
// 重新读取 DB，如果 refresh_token 已改变（说明另一个 worker 成功刷新），则返回更新后的 account
func (api *OAuthRefreshAPI) tryRecoverFromRefreshRace(ctx context.Context, usedAccount *Account) (*Account, bool) {
	if api.accountRepo == nil {
		return nil, false
	}
	reReadAccount, err := api.accountRepo.GetByID(ctx, usedAccount.ID)
	if err != nil || reReadAccount == nil {
		return nil, false
	}
	usedRT := usedAccount.GetCredential("refresh_token")
	currentRT := reReadAccount.GetCredential("refresh_token")
	if usedRT == "" || currentRT == "" {
		return nil, false
	}
	// refresh_token 不同 → 另一个 worker 已成功刷新
	if usedRT != currentRT {
		return reReadAccount, true
	}
	return nil, false
}

// MergeCredentials 将旧 credentials 中不存在于新 map 的字段保留到新 map 中
func MergeCredentials(oldCreds, newCreds map[string]any) map[string]any {
	if newCreds == nil {
		newCreds = make(map[string]any)
	}
	for k, v := range oldCreds {
		if _, exists := newCreds[k]; !exists {
			newCreds[k] = v
		}
	}
	return newCreds
}

// BuildClaudeAccountCredentials 为 Claude 平台构建 OAuth credentials map
// 消除 Claude 平台没有 BuildAccountCredentials 方法的问题
func BuildClaudeAccountCredentials(tokenInfo *TokenInfo) map[string]any {
	creds := map[string]any{
		"access_token": tokenInfo.AccessToken,
		"token_type":   tokenInfo.TokenType,
		"expires_in":   strconv.FormatInt(tokenInfo.ExpiresIn, 10),
		"expires_at":   strconv.FormatInt(tokenInfo.ExpiresAt, 10),
	}
	if tokenInfo.RefreshToken != "" {
		creds["refresh_token"] = tokenInfo.RefreshToken
	}
	if tokenInfo.Scope != "" {
		creds["scope"] = tokenInfo.Scope
	}
	return creds
}
