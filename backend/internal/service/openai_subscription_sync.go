package service

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/google/uuid"
)

type forceOpenAISubscriptionSyncKey struct{}

func WithForceOpenAISubscriptionSync(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceOpenAISubscriptionSyncKey{}, true)
}

func isForceOpenAISubscriptionSync(ctx context.Context) bool {
	return ctx.Value(forceOpenAISubscriptionSyncKey{}) == true
}

func syncOpenAISubscriptionChainA2(ctx context.Context, factory PrivacyClientFactory, tokenInfo *OpenAITokenInfo, account *Account, proxyURL string, now time.Time) chatGPTWebCallResult {
	return syncOpenAISubscriptionChainA2WithClock(ctx, factory, tokenInfo, account, proxyURL, func() time.Time { return now })
}

func syncOpenAISubscriptionChainA2WithClock(ctx context.Context, factory PrivacyClientFactory, tokenInfo *OpenAITokenInfo, account *Account, proxyURL string, clock func() time.Time) chatGPTWebCallResult {
	if clock == nil {
		clock = time.Now
	}
	now := clock()
	if tokenInfo.AuthMode == OpenAIAuthModePersonalAccessToken || (account != nil && !isOpenAIPrivacyEligible(account)) {
		return chatGPTWebCallResult{}
	}
	subjectChanged := openAIAccountSubjectChanged(tokenInfo, account)
	applySubjectChangeCleanup := func() {
		if !subjectChanged {
			return
		}
		tokenInfo.ClearSubscriptionExpiresAt = true
		tokenInfo.ClearSubscriptionCheckedAt = true
		tokenInfo.ClearWorkspaceRole = true
		if strings.TrimSpace(tokenInfo.PlanType) == "" {
			tokenInfo.ClearSubscriptionPlan = true
		}
	}

	targetID := strings.TrimSpace(tokenInfo.ChatGPTAccountID)
	if targetID == "" && account != nil {
		targetID = strings.TrimSpace(account.GetCredential("chatgpt_account_id"))
	}
	info, accountCall := fetchChatGPTAccountCheck(ctx, factory, tokenInfo.AccessToken, proxyURL, targetID, clock)
	if info.Deactivated {
		applySubjectChangeCleanup()
		tokenInfo.ClearSubscriptionExpiresAt = true
		tokenInfo.ClearWorkspaceRole = true
		setOpenAISubscriptionSuccessAt(tokenInfo, now, accountCall.nextAtAtLeast(now.Add(24*time.Hour)), OpenAISubscriptionCheckStatusDeactivated)
		return accountCall
	}

	if info.MatchedByAccountID {
		if info.PlanType != "" {
			tokenInfo.PlanType = info.PlanType
			tokenInfo.subscriptionPlanConfirmed = true
		}
		tokenInfo.SubscriptionExpiresAt = info.SubscriptionExpiresAt
		tokenInfo.SubscriptionExpiresSource = info.SubscriptionExpiresSource
		tokenInfo.SubscriptionWillRenew = info.WillRenew
		tokenInfo.WorkspaceStructure = info.Structure
		tokenInfo.WorkspaceRole = info.WorkspaceRole
		tokenInfo.ClearWorkspaceRole = info.Structure != "" && info.WorkspaceRole == ""
	} else if tokenInfo.PlanType == "" {
		tokenInfo.PlanType = info.PlanType
	}

	confirmedFree := tokenInfo.subscriptionPlanConfirmed && strings.EqualFold(tokenInfo.PlanType, "free")
	var subscriptionCall chatGPTWebCallResult
	if targetID != "" && !confirmedFree && !accountCall.blocksEgress() && accountCall.RetryAt.IsZero() && accountCall.Status != chatGPTWebUnauthorized {
		var details chatGPTSubscriptionDetails
		details, subscriptionCall = fetchChatGPTSubscriptionDetails(ctx, factory, tokenInfo.AccessToken, proxyURL, targetID, clock)
		if subscriptionCall.Status == chatGPTWebOK {
			if details.PlanType != "" {
				tokenInfo.PlanType = details.PlanType
				tokenInfo.subscriptionPlanConfirmed = true
				confirmedFree = strings.EqualFold(details.PlanType, "free")
			}
			if details.ActiveUntil != "" &&
				(tokenInfo.SubscriptionExpiresAt == "" ||
					openAISubscriptionSourceRank(details.Source) >= openAISubscriptionSourceRank(tokenInfo.SubscriptionExpiresSource)) {
				tokenInfo.SubscriptionExpiresAt = details.ActiveUntil
				tokenInfo.SubscriptionExpiresSource = details.Source
			}
			if details.WillRenew != nil {
				tokenInfo.SubscriptionWillRenew = details.WillRenew
			}
		}
	}

	upstream := accountCall
	if subscriptionCall.blocksEgress() {
		upstream = subscriptionCall
	}
	upstream.RetryAt = maxRetryAt(accountCall.RetryAt, subscriptionCall.RetryAt)

	if confirmedFree {
		applySubjectChangeCleanup()
		tokenInfo.ClearSubscriptionExpiresAt = true
		tokenInfo.SubscriptionExpiresAt = ""
		tokenInfo.SubscriptionExpiresSource = ""
		tokenInfo.SubscriptionWillRenew = nil
		if info.MissingTargetAccount {
			tokenInfo.ClearWorkspaceRole = true
		}
	} else if info.MissingTargetAccount && subscriptionCall.Status == chatGPTWebNotFound {
		applySubjectChangeCleanup()
		tokenInfo.ClearSubscriptionExpiresAt = true
		tokenInfo.ClearWorkspaceRole = true
		tokenInfo.SubscriptionExpiresAt = ""
		tokenInfo.SubscriptionExpiresSource = ""
		tokenInfo.SubscriptionWillRenew = nil
		setOpenAISubscriptionSuccessAt(tokenInfo, now, upstream.nextAtAtLeast(now.Add(24*time.Hour)), OpenAISubscriptionCheckStatusDeactivated)
		return upstream
	}

	identityChanged := openAISubscriptionIdentityChanged(tokenInfo, account)
	allowJWTExpiry := subjectChanged || (!identityChanged && !hasWebOpenAISubscriptionTime(account))
	if identityChanged && !subjectChanged && !tokenInfo.subscriptionPlanConfirmed && hasWebOpenAISubscriptionTime(account) {
		workspace := strings.TrimSpace(tokenInfo.ChatGPTAccountID)
		user := strings.TrimSpace(tokenInfo.ChatGPTUserID)
		sameWorkspace := workspace != "" && strings.EqualFold(workspace, strings.TrimSpace(account.GetCredential("chatgpt_account_id")))
		sameUser := user != "" && strings.EqualFold(user, strings.TrimSpace(account.GetCredential("chatgpt_user_id")))
		// A known Web observation outranks a plan claim for the same workspace.
		// Unsourced legacy expiries require both subject identifiers to match.
		if sameWorkspace && (sameUser || account.GetCredential("subscription_expires_source") != "") {
			tokenInfo.PlanType = account.GetCredential("plan_type")
			identityChanged = false
		}
	}
	if identityChanged {
		// Remove the prior identity's observation metadata before applying the new one.
		tokenInfo.ClearSubscriptionExpiresAt = true
		tokenInfo.ClearSubscriptionCheckedAt = true
		applySubjectChangeCleanup()
	} else if !confirmedFree && account != nil && tokenInfo.SubscriptionExpiresAt != "" {
		existingExpiry := account.GetCredential("subscription_expires_at")
		existingSource := account.GetCredential("subscription_expires_source")
		if validOpenAISubscriptionTime(existingExpiry) &&
			openAISubscriptionSourceRank(tokenInfo.SubscriptionExpiresSource) < openAISubscriptionSourceRank(existingSource) {
			newTime, newErr := time.Parse(time.RFC3339, tokenInfo.SubscriptionExpiresAt)
			existingTime, existingErr := time.Parse(time.RFC3339, existingExpiry)
			if tokenInfo.SubscriptionExpiresSource == OpenAISubscriptionSourceEntitlementRenews && newErr == nil && existingErr == nil {
				// Keep the higher-rank source label when both exact fields report the same instant;
				// accept entitlement_renews_at when it reflects a genuine renewal/change.
				if newTime.Equal(existingTime) {
					tokenInfo.SubscriptionExpiresAt = existingExpiry
					tokenInfo.SubscriptionExpiresSource = existingSource
				}
			} else {
				// Never downgrade a higher-accuracy stored expiry with a lower-accuracy fallback (e.g. +6h expires_at).
				// Preserve the stored expiry/checked_at and retry via failure backoff while keeping updated role/will_renew.
				tokenInfo.SubscriptionExpiresAt = ""
				tokenInfo.SubscriptionExpiresSource = ""
			}
		}
	}
	if allowJWTExpiry && accountCall.Status != chatGPTWebOK && subscriptionCall.Status != chatGPTWebOK && targetID != "" &&
		strings.EqualFold(strings.TrimSpace(tokenInfo.ChatGPTAccountID), targetID) &&
		validOpenAISubscriptionTime(tokenInfo.IDTokenSubscriptionActiveUntil) {
		tokenInfo.SubscriptionExpiresAt = tokenInfo.IDTokenSubscriptionActiveUntil
		tokenInfo.SubscriptionExpiresSource = OpenAISubscriptionSourceIDToken
	}

	if confirmedFree || (tokenInfo.SubscriptionExpiresAt != "" && isOpenAISubscriptionWebSource(tokenInfo.SubscriptionExpiresSource)) {
		delay, postExpiryChecks := nextOpenAISubscriptionCheck(tokenInfo, account, now, identityChanged)
		tokenInfo.SubscriptionPostExpiryChecks = postExpiryChecks
		nextAt := upstream.nextAtAtLeast(now.Add(delay))
		if upstream.blocksEgress() {
			nextAt = maxRetryAt(nextAt, now.Add(time.Hour))
		}
		setOpenAISubscriptionSuccessAt(tokenInfo, now, nextAt, OpenAISubscriptionCheckStatusOK)
	} else {
		setOpenAISubscriptionFailure(tokenInfo, account, now, upstream, identityChanged)
	}
	return upstream
}

func observeOpenAISubscriptionForAccount(ctx context.Context, proxyRepo ProxyRepository, scoped ScopedPrivacyClientFactory, fallback PrivacyClientFactory, account *Account, clock func() time.Time) (*OpenAITokenInfo, chatGPTWebCallResult) {
	if clock == nil {
		clock = time.Now
	}
	info := &OpenAITokenInfo{AccessToken: account.GetCredential("access_token")}
	proxyURL, err := resolveStrictAccountProxyURL(ctx, proxyRepo, account)
	if err != nil {
		slog.Warn("openai_subscription_refresh_proxy_failed", "account_id", account.ID, "error", err)
		upstream := chatGPTWebCallResult{Status: chatGPTWebFailed}
		setOpenAISubscriptionFailure(info, account, clock(), upstream, false)
		return info, upstream
	}
	factory := privacyFactoryForScope(scoped, fallback, fmt.Sprintf("acct:%d", account.ID))
	return info, syncOpenAISubscriptionChainA2WithClock(ctx, factory, info, account, proxyURL, clock)
}

const (
	openAISubscriptionPostExpiryFastWindow   = 3 * time.Hour
	openAISubscriptionPostExpiryFastInterval = 30 * time.Minute
)

func openAISubscriptionWillRenew(account *Account) bool {
	if account == nil || account.Credentials == nil {
		return false
	}
	v, _ := account.Credentials["subscription_will_renew"].(bool)
	return v
}

// effectiveOpenAISubscriptionNextCheckAt computes the effective due time for a persisted
// subscription check schedule. For legacy ok/fail_count=0 records whose fixed 12h
// pre-expiry interval overshot the expiry boundary, it clamps the due time to expiry on
// read without mutating Retry-After-extended, egress-cooldown, or failure schedules.
func effectiveOpenAISubscriptionNextCheckAt(account *Account) (time.Time, bool) {
	if account == nil {
		return time.Time{}, false
	}
	next, err := time.Parse(time.RFC3339, account.GetCredential("subscription_next_check_at"))
	if err != nil {
		return time.Time{}, false
	}
	if account.GetCredential("subscription_check_status") != OpenAISubscriptionCheckStatusOK ||
		account.GetCredentialAsInt64("subscription_fail_count") != 0 ||
		strings.EqualFold(strings.TrimSpace(account.GetCredential("plan_type")), "free") ||
		account.GetCredential("subscription_expires_source") != OpenAISubscriptionSourceSubscriptions {
		return next, true
	}
	expiry, expErr := time.Parse(time.RFC3339, account.GetCredential("subscription_expires_at"))
	checkedAt, chkErr := time.Parse(time.RFC3339, account.GetCredential("subscription_checked_at"))
	if expErr != nil || chkErr != nil {
		return next, true
	}
	// Legacy pre-expiry 12h schedule that jumped past expiry: clamp to expiry.
	if checkedAt.Before(expiry) && expiry.Before(next) && next.Equal(checkedAt.Add(12*time.Hour)) {
		return expiry, true
	}
	return next, true
}

func isOpenAISubscriptionCheckDue(account *Account, now time.Time) bool {
	next, ok := effectiveOpenAISubscriptionNextCheckAt(account)
	return !ok || !next.After(now)
}

func hasWebOpenAISubscriptionTime(account *Account) bool {
	if account == nil || !validOpenAISubscriptionTime(account.GetCredential("subscription_expires_at")) {
		return false
	}
	source := account.GetCredential("subscription_expires_source")
	// Existing unsourced expiries were read from the Web before source tracking.
	return source == "" || isOpenAISubscriptionWebSource(source)
}

func isOpenAISubscriptionWebSource(source string) bool {
	switch source {
	case OpenAISubscriptionSourceSubscriptions, OpenAISubscriptionSourceEntitlementRenews, OpenAISubscriptionSourceEntitlementExpires:
		return true
	default:
		return false
	}
}

func nextOpenAISubscriptionCheck(tokenInfo *OpenAITokenInfo, account *Account, now time.Time, identityChanged bool) (time.Duration, int) {
	expiresAt := ""
	plan := ""
	willRenew := false
	hasObservedExpiry := false
	if tokenInfo != nil {
		expiresAt = tokenInfo.SubscriptionExpiresAt
		plan = tokenInfo.PlanType
		hasObservedExpiry = expiresAt != ""
		if tokenInfo.SubscriptionWillRenew != nil {
			willRenew = *tokenInfo.SubscriptionWillRenew
		}
	}
	if account != nil && !identityChanged {
		if expiresAt == "" && (tokenInfo == nil || !tokenInfo.ClearSubscriptionExpiresAt) {
			expiresAt = account.GetCredential("subscription_expires_at")
		}
		if plan == "" {
			plan = account.GetCredential("plan_type")
		}
		if !hasObservedExpiry && (tokenInfo == nil || tokenInfo.SubscriptionWillRenew == nil) {
			willRenew = openAISubscriptionWillRenew(account)
		}
	}
	expiry, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil || strings.EqualFold(plan, "free") || expiry.Sub(now) > 72*time.Hour {
		return 24 * time.Hour, 0
	}
	if expiry.After(now) {
		remaining := expiry.Sub(now)
		if remaining < 12*time.Hour {
			return remaining, 0
		}
		return 12 * time.Hour, 0
	}
	if !willRenew {
		return 24 * time.Hour, 0
	}
	if now.Before(expiry.Add(openAISubscriptionPostExpiryFastWindow)) {
		return openAISubscriptionPostExpiryFastInterval, 0
	}
	previousChecks := 0
	if account != nil && !identityChanged {
		previousExpiry, prevErr := time.Parse(time.RFC3339, account.GetCredential("subscription_expires_at"))
		previousChecked, chkErr := time.Parse(time.RFC3339, account.GetCredential("subscription_checked_at"))
		if prevErr == nil && previousExpiry.Equal(expiry) && (chkErr != nil || !previousChecked.Before(expiry.Add(openAISubscriptionPostExpiryFastWindow))) {
			previousChecks = int(account.GetCredentialAsInt64("subscription_post_expiry_checks"))
			if previousChecks < 0 {
				previousChecks = 0
			}
		}
	}
	delays := [...]time.Duration{6 * time.Hour, 24 * time.Hour}
	delay := delays[min(previousChecks, len(delays)-1)]
	return delay, min(previousChecks+1, len(delays))
}

func setOpenAISubscriptionSuccess(tokenInfo *OpenAITokenInfo, now time.Time, delay time.Duration, status string) {
	setOpenAISubscriptionSuccessAt(tokenInfo, now, now.Add(delay), status)
}

func setOpenAISubscriptionSuccessAt(tokenInfo *OpenAITokenInfo, now, nextAt time.Time, status string) {
	tokenInfo.SubscriptionCheckedAt = now.UTC().Format(time.RFC3339Nano)
	tokenInfo.SubscriptionNextCheckAt = nextAt.UTC().Format(time.RFC3339Nano)
	tokenInfo.SubscriptionCheckStatus = status
	tokenInfo.SubscriptionFailCount = 0
}

func setOpenAISubscriptionFailure(tokenInfo *OpenAITokenInfo, account *Account, now time.Time, call chatGPTWebCallResult, identityChanged bool) {
	previousFailures := int64(0)
	if !identityChanged {
		previousFailures = account.GetCredentialAsInt64("subscription_fail_count")
	}
	if previousFailures < 0 {
		previousFailures = 0
	}
	tokenInfo.SubscriptionFailCount = int(min(previousFailures, 1<<31-2)) + 1
	delays := [...]time.Duration{time.Hour, 6 * time.Hour, 24 * time.Hour}
	nextAt := call.nextAtAtLeast(now.Add(delays[min(tokenInfo.SubscriptionFailCount, len(delays))-1]))
	tokenInfo.SubscriptionNextCheckAt = nextAt.UTC().Format(time.RFC3339Nano)
	switch call.Status {
	case chatGPTWebCFBlocked:
		tokenInfo.SubscriptionCheckStatus = OpenAISubscriptionCheckStatusCFBlocked
	case chatGPTWebRateLimited:
		tokenInfo.SubscriptionCheckStatus = OpenAISubscriptionCheckStatusRateLimited
	default:
		tokenInfo.SubscriptionCheckStatus = OpenAISubscriptionCheckStatusFailed
	}
}

func openAISubscriptionSourceRank(source string) int {
	switch source {
	case OpenAISubscriptionSourceSubscriptions:
		return 4
	case OpenAISubscriptionSourceEntitlementRenews:
		return 3
	case OpenAISubscriptionSourceEntitlementExpires:
		return 2
	case OpenAISubscriptionSourceIDToken:
		return 1
	default:
		return 0
	}
}

var openAISubscriptionCredentialKeys = [...]string{
	"plan_type", "subscription_expires_at", "subscription_expires_source", "subscription_will_renew",
	"workspace_role", "workspace_structure", "subscription_checked_at", "subscription_next_check_at",
	"subscription_check_status", "subscription_fail_count", "subscription_post_expiry_checks",
}

// OpenAISubscriptionCredentialKeys returns all subscription/role credential keys managed by sync.
func OpenAISubscriptionCredentialKeys() []string {
	return append([]string(nil), openAISubscriptionCredentialKeys[:]...)
}

// IsOpenAISubscriptionCredentialKey limits subscription writes to display and schedule metadata.
func IsOpenAISubscriptionCredentialKey(key string) bool {
	return slices.Contains(openAISubscriptionCredentialKeys[:], key)
}

func openAISubscriptionCredentialPatch(info *OpenAITokenInfo) (map[string]any, []string) {
	updates := make(map[string]any)
	var deletes []string
	if info == nil {
		return updates, deletes
	}
	if info.subscriptionPlanConfirmed && info.PlanType != "" {
		updates["plan_type"] = info.PlanType
	}
	if info.ClearSubscriptionPlan {
		deletes = append(deletes, "plan_type")
	}
	if info.ClearSubscriptionExpiresAt {
		deletes = append(deletes, "subscription_expires_at", "subscription_expires_source", "subscription_will_renew", "subscription_post_expiry_checks")
	} else if info.SubscriptionCheckStatus == OpenAISubscriptionCheckStatusOK && info.SubscriptionWillRenew == nil {
		deletes = append(deletes, "subscription_will_renew")
	}
	if info.ClearSubscriptionCheckedAt {
		deletes = append(deletes, "subscription_checked_at", "subscription_post_expiry_checks")
	}
	if info.ClearWorkspaceRole {
		deletes = append(deletes, "workspace_role", "workspace_structure")
	}
	for key, value := range map[string]string{
		"subscription_expires_at":     info.SubscriptionExpiresAt,
		"subscription_expires_source": info.SubscriptionExpiresSource,
		"workspace_role":              info.WorkspaceRole,
		"workspace_structure":         info.WorkspaceStructure,
		"subscription_checked_at":     info.SubscriptionCheckedAt,
		"subscription_next_check_at":  info.SubscriptionNextCheckAt,
		"subscription_check_status":   info.SubscriptionCheckStatus,
	} {
		if value != "" {
			updates[key] = value
		}
	}
	if info.SubscriptionWillRenew != nil {
		updates["subscription_will_renew"] = *info.SubscriptionWillRenew
	}
	if info.SubscriptionCheckStatus != "" {
		updates["subscription_fail_count"] = info.SubscriptionFailCount
	}
	if info.SubscriptionPostExpiryChecks > 0 {
		updates["subscription_post_expiry_checks"] = info.SubscriptionPostExpiryChecks
	} else if info.SubscriptionCheckStatus == OpenAISubscriptionCheckStatusOK || info.SubscriptionCheckStatus == OpenAISubscriptionCheckStatusDeactivated {
		deletes = append(deletes, "subscription_post_expiry_checks")
	}
	return updates, deletes
}

type openAISubscriptionStateWriter interface {
	UpdateOpenAISubscriptionState(ctx context.Context, id int64, expectedIdentity *Account, credUpdates map[string]any, credDeleteKeys []string) (bool, error)
}

type OpenAISubscriptionRefreshRepository interface {
	openAISubscriptionStateWriter
	ListWithFilters(ctx context.Context, params pagination.PaginationParams, platform, accountType, status, search string, groupID int64, privacyMode string) ([]Account, *pagination.PaginationResult, error)
}

const (
	openAISubscriptionRefreshLeaderKey = "openai:subscription:refresh:leader"
	openAISubscriptionRefreshLeaderTTL = 30 * time.Minute
	openAISubscriptionRefreshInterval  = 15 * time.Minute
	openAISubscriptionRefreshPageSize  = 100
)

type OpenAISubscriptionRefreshService struct {
	repo          OpenAISubscriptionRefreshRepository
	proxyRepo     ProxyRepository
	clientFactory ScopedPrivacyClientFactory
	locks         LeaderLockCache

	ctx            context.Context
	cancel         context.CancelFunc
	mu             sync.Mutex
	started        bool
	wg             sync.WaitGroup
	cycleMu        sync.Mutex
	egressCooldown map[string]time.Time // protected by cycleMu
	now            func() time.Time
}

func NewOpenAISubscriptionRefreshService(repo OpenAISubscriptionRefreshRepository, proxyRepo ProxyRepository, factory ScopedPrivacyClientFactory, locks LeaderLockCache) *OpenAISubscriptionRefreshService {
	ctx, cancel := context.WithCancel(context.Background())
	return &OpenAISubscriptionRefreshService{repo: repo, proxyRepo: proxyRepo, clientFactory: factory, locks: locks, ctx: ctx, cancel: cancel, egressCooldown: make(map[string]time.Time), now: time.Now}
}

func (s *OpenAISubscriptionRefreshService) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.ctx.Err() != nil {
		return
	}
	s.started = true
	s.wg.Go(func() {
		if waitOutOpenAIQuotaSnapshotRetryDelay(s.ctx, time.Minute+rand.N(2*time.Minute+1)) != nil {
			return
		}
		ticker := time.NewTicker(openAISubscriptionRefreshInterval)
		defer ticker.Stop()
		for {
			if err := s.RunOnce(s.ctx); err != nil && s.ctx.Err() == nil {
				slog.Warn("openai_subscription_refresh_cycle_failed", "error", err)
			}
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (s *OpenAISubscriptionRefreshService) Stop() {
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *OpenAISubscriptionRefreshService) RunOnce(ctx context.Context) error {
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return s.ctx.Err()
	}
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	if !s.cycleMu.TryLock() {
		return nil
	}
	defer s.cycleMu.Unlock()

	// Bound the sweep to less than one lease, even for a backlog of due accounts.
	ctx, cancel := context.WithTimeout(ctx, openAISubscriptionRefreshLeaderTTL-5*time.Second)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	if s.locks != nil {
		owner := uuid.NewString()
		lockCtx, cancelLock := context.WithTimeout(ctx, 2*time.Second)
		acquired, err := s.locks.TryAcquireLeaderLock(lockCtx, openAISubscriptionRefreshLeaderKey, owner, openAISubscriptionRefreshLeaderTTL)
		cancelLock()
		if err != nil || !acquired {
			return err
		}
		defer func() {
			releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancelRelease()
			if err := s.locks.ReleaseLeaderLock(releaseCtx, openAISubscriptionRefreshLeaderKey, owner); err != nil {
				slog.Warn("openai_subscription_refresh_leader_release_failed", "error", err)
			}
		}()
	}

	for egress, until := range s.egressCooldown {
		if !until.After(s.now()) {
			delete(s.egressCooldown, egress)
		}
	}
	for page := 1; ; page++ {
		accounts, result, err := s.repo.ListWithFilters(ctx, pagination.PaginationParams{
			Page: page, PageSize: openAISubscriptionRefreshPageSize, SortBy: "id", SortOrder: pagination.SortOrderAsc,
		}, PlatformOpenAI, AccountTypeOAuth, "", "", 0, "")
		if err != nil {
			return fmt.Errorf("list OpenAI subscription accounts page %d: %w", page, err)
		}
		for i := range accounts {
			if err := ctx.Err(); err != nil {
				return err
			}
			account := &accounts[i]
			now := s.now()
			if !isOpenAIPrivacyEligible(account) || account.Status != StatusActive {
				continue
			}
			if !isOpenAISubscriptionCheckDue(account, now) {
				continue
			}
			accessToken := strings.TrimSpace(account.GetCredential("access_token"))
			tokenExpired := false
			if expiresAt := account.GetOpenAITokenExpiresAt(); expiresAt != nil && !expiresAt.After(now) {
				tokenExpired = true
			}
			if accessToken == "" || tokenExpired {
				if tokenExpired && strings.TrimSpace(account.GetOpenAIRefreshToken()) != "" {
					continue
				}
				s.recordUnusableCredentialsFailure(ctx, account, now)
				continue
			}
			egress := accountEgressKey(account)
			if s.egressCooldown[egress].After(now) {
				continue
			}
			s.refreshAccount(ctx, account, egress, now)
		}
		if len(accounts) < openAISubscriptionRefreshPageSize || result == nil || page >= result.Pages {
			return ctx.Err()
		}
	}
}

func (s *OpenAISubscriptionRefreshService) refreshAccount(ctx context.Context, account *Account, egress string, _ time.Time) {
	info, upstream := observeOpenAISubscriptionForAccount(ctx, s.proxyRepo, s.clientFactory, nil, account, s.now)
	now := s.now()
	cooldownUntil := upstream.RetryAt
	if upstream.blocksEgress() {
		cooldownUntil = maxRetryAt(cooldownUntil, now.Add(time.Hour))
	}
	if cooldownUntil.After(now) {
		s.egressCooldown[egress] = cooldownUntil
	}
	if info.SubscriptionFailCount > 0 || cooldownUntil.After(now) {
		slog.Warn("openai_subscription_refresh_upstream_failed", "account_id", account.ID, "status", info.SubscriptionCheckStatus, "upstream_status", upstream.Status)
	}
	if ctx.Err() == nil {
		updates, deletes := openAISubscriptionCredentialPatch(info)
		if _, err := s.repo.UpdateOpenAISubscriptionState(ctx, account.ID, account, updates, deletes); err != nil {
			slog.Warn("openai_subscription_refresh_write_failed", "account_id", account.ID, "error", err)
		}
	}
}

func (s *OpenAISubscriptionRefreshService) recordUnusableCredentialsFailure(ctx context.Context, account *Account, now time.Time) {
	if ctx.Err() != nil {
		return
	}
	info := &OpenAITokenInfo{}
	setOpenAISubscriptionFailure(info, account, now, chatGPTWebCallResult{Status: chatGPTWebFailed}, false)
	updates, deletes := openAISubscriptionCredentialPatch(info)
	if _, err := s.repo.UpdateOpenAISubscriptionState(ctx, account.ID, account, updates, deletes); err != nil {
		slog.Warn("openai_subscription_refresh_write_failed", "account_id", account.ID, "error", err)
	}
}
