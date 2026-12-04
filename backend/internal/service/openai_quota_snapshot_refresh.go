package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/google/uuid"
)

const (
	openAIQuotaSnapshotRefreshPageSize = 100
	// Two read endpoints, each with up to two 20-second attempts, plus token
	// acquisition and snapshot persistence. Each attempt remains independently bounded.
	openAIQuotaSnapshotRefreshAccountTimeout = 100 * time.Second
	openAIQuotaSnapshotRefreshRetryDelay     = 10 * time.Second
	openAIQuotaSnapshotRefreshInitialMax     = 2 * time.Minute
	openAIQuotaSnapshotRefreshLeaderLockKey  = "openai:quota:snapshot:refresh:leader"
	openAIQuotaSnapshotRefreshLeaderLockTTL  = 30 * time.Minute
	quotaSnapshotProbeInterval               = 2 * time.Minute
)

var errQuotaEgressDeferred = errors.New("quota query deferred by egress probe tracker")
var errQuotaEgressRecovered = errors.New("quota egress probe recovered; full refresh is due")

type quotaSnapshotEgressKey struct{}

func quotaSnapshotCycleKey(account *Account) string {
	if member := OpenAIConsumptionIdentity(account); member != "" {
		return accountEgressKey(account) + "|" + member
	}
	return ""
}

// OpenAIQuotaSnapshotRefreshRepository is intentionally narrower than
// AccountRepository so the periodic scanner can be tested without the rest of
// the account mutation surface.
type OpenAIQuotaSnapshotRefreshRepository interface {
	ListWithFilters(
		ctx context.Context,
		params pagination.PaginationParams,
		platform, accountType, status, search string,
		groupID int64,
		privacyMode string,
	) ([]Account, *pagination.PaginationResult, error)
	GetByID(ctx context.Context, id int64) (*Account, error)
	ListShadowsByParent(ctx context.Context, parentID int64) ([]*Account, error)
	UpdateOpenAICodexWhamSnapshotIfNewer(
		ctx context.Context,
		accountID int64,
		expectedIdentity *Account,
		expectedWhamUpdatedAt string,
		updates map[string]any,
	) (bool, error)
	UpdateOpenAIResetCreditSnapshotIfNewer(
		ctx context.Context,
		accountID int64,
		expectedIdentity *Account,
		expectedFetchedAt string,
		snapshot *OpenAIResetCreditSnapshot,
	) (bool, error)
}

type openAIQuotaUsageReader interface {
	QueryUsage(ctx context.Context, accountID int64) (*OpenAIQuotaUsage, error)
}

// OpenAIQuotaSnapshotRecoveryReconciler triggers persisted-state recovery from an
// authoritative WHAM snapshot right after the periodic refresher persists a newer
// generation. Implementations must fail closed unless the database row still
// carries the expected snapshot generation.
type OpenAIQuotaSnapshotRecoveryReconciler interface {
	AccountSchedulingThresholdSnapshotPolicyReconciler
	OpenAICodexQuotaRateLimitSnapshotReconciler
}

// OpenAIQuotaSnapshotRefreshService periodically refreshes read-only quota
// snapshots. It never calls ResetCredit or any other consumption API.
type OpenAIQuotaSnapshotRefreshService struct {
	repo         OpenAIQuotaSnapshotRefreshRepository
	quotaService openAIQuotaUsageReader
	lockCache    LeaderLockCache
	db           *sql.DB
	instanceID   string

	// reconciler triggers scheduling-threshold pause and quota-429 recovery
	// after a fresh authoritative WHAM snapshot has been persisted. It is
	// optional: without it the refresher stays read-only display plumbing.
	reconciler OpenAIQuotaSnapshotRecoveryReconciler

	// settingService supplies the current global scheduling thresholds so the
	// recovery evaluation honors threshold relaxations immediately. Optional.
	settingService *SettingService

	parentCtx    context.Context
	parentCancel context.CancelFunc
	wg           sync.WaitGroup
	mu           sync.Mutex
	cycleMu      sync.Mutex
	started      bool
	stopped      bool

	now            func() time.Time
	initialDelay   func() time.Duration
	nextDelay      func() time.Duration
	accountTimeout time.Duration
	retryWait      func(ctx context.Context, delay time.Duration) error
	nextRefresh    map[int64]time.Time // protected by cycleMu
	failures       map[int64]int
	cycleUsage     map[string]*OpenAIQuotaUsage
	cycleErrors    map[string]error
	egress         *egressProbeTracker
}

func NewOpenAIQuotaSnapshotRefreshService(
	repo OpenAIQuotaSnapshotRefreshRepository,
	quotaService openAIQuotaUsageReader,
) *OpenAIQuotaSnapshotRefreshService {
	ctx, cancel := context.WithCancel(context.Background())
	s := &OpenAIQuotaSnapshotRefreshService{
		repo:           repo,
		quotaService:   quotaService,
		instanceID:     uuid.NewString(),
		parentCtx:      ctx,
		parentCancel:   cancel,
		now:            time.Now,
		initialDelay:   randomOpenAIQuotaSnapshotInitialDelay,
		nextDelay:      randomOpenAIQuotaSnapshotRefreshDelay,
		accountTimeout: openAIQuotaSnapshotRefreshAccountTimeout,
		retryWait:      waitOutOpenAIQuotaSnapshotRetryDelay,
		nextRefresh:    make(map[int64]time.Time),
		failures:       make(map[int64]int),
	}
	s.egress = newEgressProbeTracker("openai_quota_snapshot", quotaSnapshotProbeInterval, func() time.Time { return s.now() })
	return s
}

func (s *OpenAIQuotaSnapshotRefreshService) SetLeaderLock(lockCache LeaderLockCache, db *sql.DB) {
	if s == nil {
		return
	}
	s.lockCache = lockCache
	s.db = db
}

// SetRecoveryReconciler wires the quota-driven recovery reconciler (usually
// *RateLimitService). The refresher itself never mutates account state directly;
// recovery is delegated to the same CAS-guarded entry points used by the
// account-usage query path.
func (s *OpenAIQuotaSnapshotRefreshService) SetRecoveryReconciler(reconciler OpenAIQuotaSnapshotRecoveryReconciler) {
	if s == nil {
		return
	}
	s.reconciler = reconciler
}

// SetSettingService wires the settings source for current global scheduling
// thresholds (recovery honors threshold relaxations immediately). Optional.
func (s *OpenAIQuotaSnapshotRefreshService) SetSettingService(settingService *SettingService) {
	if s == nil {
		return
	}
	s.settingService = settingService
}

func (s *OpenAIQuotaSnapshotRefreshService) Start() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.wg.Add(1)
	s.mu.Unlock()
	go s.runLoop()
}

func (s *OpenAIQuotaSnapshotRefreshService) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	s.parentCancel()
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *OpenAIQuotaSnapshotRefreshService) runLoop() {
	defer s.wg.Done()
	delay := s.initialDelay()
	for {
		timer := time.NewTimer(delay)
		select {
		case <-s.parentCtx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-timer.C:
		}

		if err := s.RunOnce(s.parentCtx); err != nil && s.parentCtx.Err() == nil {
			slog.Warn("openai_quota_snapshot_refresh_cycle_failed", "error", err)
		}
		// Due times belong to individual accounts, not to the end of a sweep.
		// A failed account becomes due independently of healthy accounts.
		delay = time.Minute
	}
}

func randomOpenAIQuotaSnapshotInitialDelay() time.Duration {
	return time.Duration(rand.Int64N(int64(openAIQuotaSnapshotRefreshInitialMax) + 1))
}

func randomOpenAIQuotaSnapshotRefreshDelay() time.Duration {
	return openAIQuotaSnapshotRefreshDelay(rand.IntN(6))
}

func openAIQuotaSnapshotRefreshDelay(randomIndex int) time.Duration {
	return time.Duration(10+randomIndex) * time.Minute
}

// RunOnce scans every undeleted OpenAI OAuth parent account. Persistent status,
// schedulable, cooldown and transient rate-limit state are deliberately not
// considered: display caches must keep refreshing even when routing is off.
func (s *OpenAIQuotaSnapshotRefreshService) RunOnce(ctx context.Context) error {
	if s == nil || s.repo == nil || s.quotaService == nil {
		return nil
	}
	s.cycleMu.Lock()
	defer s.cycleMu.Unlock()

	release, acquired, err := s.tryAcquireLeaderLock(ctx)
	if err != nil {
		return fmt.Errorf("acquire OpenAI quota snapshot refresh leader lock: %w", err)
	}
	if !acquired {
		return nil
	}
	defer release()
	s.cycleUsage = make(map[string]*OpenAIQuotaUsage)
	s.cycleErrors = make(map[string]error)
	defer func() { s.cycleUsage = nil; s.cycleErrors = nil }()
	seen := make(map[int64]bool)

	for page := 1; ; page++ {
		accounts, result, err := s.repo.ListWithFilters(
			ctx,
			pagination.PaginationParams{
				Page:      page,
				PageSize:  openAIQuotaSnapshotRefreshPageSize,
				SortBy:    "id",
				SortOrder: pagination.SortOrderAsc,
			},
			PlatformOpenAI,
			AccountTypeOAuth,
			"",
			"",
			0,
			"",
		)
		if err != nil {
			return fmt.Errorf("list OpenAI OAuth accounts page %d: %w", page, err)
		}

		for i := range accounts {
			if err := ctx.Err(); err != nil {
				return err
			}
			account := accounts[i]
			if !account.IsOpenAIOAuth() || account.IsShadow() {
				continue
			}
			// Skip disabled or errored accounts so dead/revoked credentials do not
			// generate pointless background WHAM traffic. Active accounts (including
			// schedulable=false and rate-limited active accounts) continue refreshing.
			if account.Status == StatusDisabled || account.Status == StatusError {
				continue
			}
			seen[account.ID] = true
			faulted := s.egress.isFaulted(accountEgressKey(&account))
			active := false
			if activity, ok := s.repo.(interface {
				HasRecentOpenAIConsumption(context.Context, string, time.Time) (bool, error)
			}); ok {
				var activityErr error
				active, activityErr = activity.HasRecentOpenAIConsumption(ctx, OpenAIConsumptionIdentity(&account), s.now().Add(-5*time.Minute))
				if activityErr != nil {
					return fmt.Errorf("read OpenAI sampling activity: %w", activityErr)
				}
			}
			// Newly active members do not wait for an already scheduled idle sweep.
			nextRefresh, scheduled := s.nextRefresh[account.ID]
			if !faulted && s.now().Before(nextRefresh) && (!active || s.failures[account.ID] > 0 || nextRefresh.Sub(s.now()) <= time.Minute) {
				continue
			}
			// Persisted success also bounds request frequency after restarts or
			// leadership changes between service instances.
			minimum := 10 * time.Minute
			if active {
				minimum = time.Minute
			}
			// A zero due time marks a successful probe awaiting a full refresh.
			probeFollowupDue := scheduled && nextRefresh.IsZero()
			checkFreshness := !faulted && !probeFollowupDue && s.failures[account.ID] == 0
			if fetched, err := time.Parse(time.RFC3339Nano, codexWhamSnapshotGeneration(account.Extra)); checkFreshness && err == nil && s.now().Sub(fetched) < minimum {
				continue
			}
			if checkFreshness && !active {
				if snapshot, ok := account.Extra[openaiQuotaResetCreditsKey].(map[string]any); ok {
					if fetched, err := time.Parse(time.RFC3339Nano, fmt.Sprint(snapshot["fetched_at"])); err == nil && s.now().Sub(fetched) < minimum {
						continue
					}
				}
			}
			// Serial on purpose: one upstream query at a time keeps the request
			// footprint minimal and avoids concurrent-quota-check failures.
			err := s.refreshAccountWithRetry(ctx, &account)
			switch {
			case errors.Is(err, errQuotaEgressRecovered):
				s.nextRefresh[account.ID] = time.Time{}
			case errors.Is(err, errQuotaEgressDeferred):
				// Egress failures and skips do not change an account's due time or backoff.
			case err != nil:
				if key := quotaSnapshotCycleKey(&account); key != "" {
					s.cycleErrors[key] = err
				}
				slog.Warn("openai_quota_snapshot_refresh_account_failed", "account_id", account.ID, "error", err)
				s.failures[account.ID] = min(s.failures[account.ID]+1, 4)
				delay := min(time.Duration(1<<(s.failures[account.ID]-1))*time.Minute, 5*time.Minute)
				switch openAIHealthErrorKind(err) {
				case "auth_invalid", "auth_refresh_required", "permission_denied", "quota_exhausted", "rate_limited":
					delay = s.nextDelay()
				}
				s.nextRefresh[account.ID] = s.now().Add(delay)
			default:
				delete(s.failures, account.ID)
				delay := s.nextDelay()
				if active {
					delay = time.Minute
				}
				s.nextRefresh[account.ID] = s.now().Add(delay)
			}
			if !s.renewLeaderLock(ctx) {
				return fmt.Errorf("OpenAI quota snapshot refresh leader lock lost after account %d", account.ID)
			}
		}

		if len(accounts) < openAIQuotaSnapshotRefreshPageSize || result == nil || page >= result.Pages {
			for id := range s.nextRefresh {
				if !seen[id] {
					delete(s.nextRefresh, id)
					delete(s.failures, id)
				}
			}
			return nil
		}
	}
}

// renewLeaderLock extends the leader lock TTL after each account. It returns false
// when the lock was lost (expired or re-acquired by a peer) or when renewal
// errored, in which case the caller must stop the cycle: continuing without a
// verified lease risks two instances sweeping concurrently. Backends without a
// TTL (DB advisory lock, no coordination backend) have nothing to renew.
func (s *OpenAIQuotaSnapshotRefreshService) renewLeaderLock(ctx context.Context) bool {
	if s.lockCache == nil {
		return true
	}
	renewCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	renewed, err := s.lockCache.RenewLeaderLock(
		renewCtx,
		openAIQuotaSnapshotRefreshLeaderLockKey,
		s.instanceID,
		openAIQuotaSnapshotRefreshLeaderLockTTL,
	)
	if err != nil {
		slog.Warn("openai_quota_snapshot_refresh_leader_lock_renew_failed", "error", err)
		return false
	}
	if !renewed {
		slog.Warn("openai_quota_snapshot_refresh_leader_lock_lost")
	}
	return renewed
}

// waitOutOpenAIQuotaSnapshotRetryDelay sleeps for the retry delay but wakes up
// immediately when ctx is canceled so shutdowns never wait out the timer.
func waitOutOpenAIQuotaSnapshotRetryDelay(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// refreshAccountWithRetry runs one full account refresh and, on failure, waits
// out a short cooldown before trying exactly once more with a fresh per-account
// timeout. The wait intentionally sits outside the timeout budget: the timeout
// only bounds an upstream query, not the cooldown.
func (s *OpenAIQuotaSnapshotRefreshService) refreshAccountWithRetry(ctx context.Context, account *Account) error {
	faulted := s.egress.isFaulted(accountEgressKey(account))
	if key := quotaSnapshotCycleKey(account); !faulted && key != "" && s.cycleErrors[key] != nil && s.cycleUsage[key] == nil {
		return s.cycleErrors[key]
	}
	firstCtx, cancelFirst := context.WithTimeout(ctx, s.accountTimeout)
	firstErr := s.refreshAccount(firstCtx, account)
	cancelFirst()
	if firstErr == nil || faulted || errors.Is(firstErr, errQuotaEgressRecovered) {
		return firstErr
	}
	// Upstream read failures have already exhausted their bounded retries.
	if errors.Is(firstErr, errQuotaEgressDeferred) || errors.Is(firstErr, context.Canceled) || strings.HasPrefix(infraerrors.Reason(firstErr), "OPENAI_UPSTREAM_") || ctx.Err() != nil {
		return firstErr
	}
	slog.Warn("openai_quota_snapshot_refresh_account_retry_scheduled",
		"account_id", account.ID, "retry_delay", openAIQuotaSnapshotRefreshRetryDelay, "error", firstErr)
	if waitErr := s.retryWait(ctx, openAIQuotaSnapshotRefreshRetryDelay); waitErr != nil {
		// Context canceled while waiting (shutdown) — give up without retrying.
		return firstErr
	}

	retryCtx, cancelRetry := context.WithTimeout(ctx, s.accountTimeout)
	defer cancelRetry()
	if retryErr := s.refreshAccount(retryCtx, account); retryErr != nil {
		return fmt.Errorf("first attempt: %v; retry after %s: %w", firstErr, openAIQuotaSnapshotRefreshRetryDelay, retryErr)
	}
	return nil
}

func (s *OpenAIQuotaSnapshotRefreshService) refreshAccount(ctx context.Context, account *Account) error {
	member := OpenAIConsumptionIdentity(account)
	cycleKey := quotaSnapshotCycleKey(account)
	egressKey := accountEgressKey(account)
	usage := s.cycleUsage[cycleKey]
	if s.egress.isFaulted(egressKey) {
		usage = nil
	}
	if usage != nil {
		current, err := s.repo.GetByID(ctx, account.ID)
		if err != nil {
			return err
		}
		if current == nil || quotaSnapshotCycleKey(current) != cycleKey {
			return fmt.Errorf("OpenAI member changed during grouped quota refresh")
		}
		copy := *usage
		copy.queryIdentity = current
		usage = &copy
	} else {
		attempt, allowed := s.egress.begin(egressKey)
		if !allowed {
			return errQuotaEgressDeferred
		}
		requestCtx := attempt.requestContext(ctx)
		var err error
		if bg, ok := s.quotaService.(interface {
			QueryUsageBackground(context.Context, int64) (*OpenAIQuotaUsage, error)
		}); ok {
			usage, err = bg.QueryUsageBackground(context.WithValue(requestCtx, quotaSnapshotEgressKey{}, attempt), account.ID)
		} else {
			usage, err = s.quotaService.QueryUsage(requestCtx, account.ID)
		}
		probeErr := err
		if err == nil && usage == nil {
			probeErr = errors.New("upstream returned an empty quota snapshot")
		}
		// The probe checks WHAM. Reset credit warnings are handled per account.
		networkFailure := attempt.finish(probeErr)
		if probeErr != nil {
			if networkFailure {
				return errQuotaEgressDeferred
			}
			return probeErr
		}
		if attempt.probe {
			return errQuotaEgressRecovered
		}
		if member != "" && s.cycleUsage != nil && OpenAIConsumptionIdentity(usage.queryIdentity) == member {
			s.cycleUsage[cycleKey] = usage
		}
	}
	if usage.windowsObservedAt.IsZero() {
		return fmt.Errorf("quota snapshot omitted its window observation time")
	}
	if checker, ok := s.quotaService.(interface{ IsResetGenerationCurrent(*OpenAIQuotaUsage) bool }); ok && !checker.IsResetGenerationCurrent(usage) {
		return nil
	}
	creditObservedAt := usage.resetCreditsObservedAt.UTC()
	if creditObservedAt.IsZero() && usage.resetCreditsIncomplete {
		creditObservedAt = usage.windowsObservedAt.UTC()
	}
	if creditObservedAt.IsZero() && !usage.resetCreditsReused {
		creditObservedAt = s.now().UTC()
	}

	whamUpdates := buildCodexWhamWindowExtraUpdates(usage, usage.windowsObservedAt, false)
	var firstErr error
	whamPersisted, err := s.persistWhamSnapshot(ctx, account.ID, usage.queryIdentity, whamUpdates)
	if err != nil {
		firstErr = err
	}
	if !usage.resetCreditsReused && !creditObservedAt.IsZero() {
		if err := s.persistResetCreditSnapshot(ctx, account.ID, usage.queryIdentity, usage.RateLimitResetCredits, creditObservedAt, usage.resetCreditsIncomplete); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// A freshly persisted authoritative WHAM generation can prove that a
	// threshold-triggered pause or a quota-derived 429 has already recovered.
	// Trigger the same CAS-guarded recovery as the account-usage query path so
	// gateway-only deployments are not stuck until an admin opens the usage
	// panel. Failures never interrupt the refresh cycle.
	if whamPersisted {
		s.reconcileQuotaRecoveryAfterPersist(ctx, account.ID, codexWhamSnapshotGeneration(whamUpdates))
	}

	shadows, err := s.repo.ListShadowsByParent(ctx, account.ID)
	if err != nil {
		if firstErr != nil {
			return fmt.Errorf("persist parent snapshot: %v; list Spark shadows: %w", firstErr, err)
		}
		return fmt.Errorf("list Spark shadows: %w", err)
	}
	for _, shadow := range shadows {
		if shadow == nil || !shadow.IsShadow() {
			continue
		}
		if _, err := s.persistWhamSnapshot(ctx, shadow.ID, usage.queryIdentity, buildCodexWhamWindowExtraUpdates(usage, usage.windowsObservedAt, true)); err != nil && firstErr == nil {
			firstErr = err
		}
		if !creditObservedAt.IsZero() {
			if err := s.persistResetCreditSnapshot(ctx, shadow.ID, usage.queryIdentity, usage.RateLimitResetCredits, creditObservedAt, usage.resetCreditsIncomplete); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr == nil && usage.Warning != nil {
		return infraerrors.New(http.StatusBadGateway, "OPENAI_UPSTREAM_"+strings.ToUpper(usage.Warning.Kind), usage.Warning.Message)
	}
	return firstErr
}

// reconcileQuotaRecoveryAfterPersist reloads the canonical account row and asks
// the reconciler to clear a scheduling-threshold pause and/or a quota-derived
// 429 using the exact WHAM generation that was just persisted. The expected
// generation deliberately comes from the persisted updates (not from any
// in-memory account copy) so the repository CAS matches the query-path
// semantics. Individual reconcile failures are logged and never abort the
// refresh cycle.
func (s *OpenAIQuotaSnapshotRefreshService) reconcileQuotaRecoveryAfterPersist(ctx context.Context, accountID int64, expectedGeneration string) {
	if s.reconciler == nil || accountID <= 0 || expectedGeneration == "" {
		return
	}
	canonical, err := s.repo.GetByID(ctx, accountID)
	if err != nil || canonical == nil {
		slog.Warn("openai_quota_snapshot_recovery_reload_failed", "account_id", accountID, "error", err)
		return
	}

	var currentThresholds map[string]int
	if s.settingService != nil {
		currentThresholds = s.settingService.GetAccountSchedulingThresholds(ctx)
	}
	if shouldClearOpenAISchedulingThresholdPause(canonical, s.now(), currentThresholds) {
		if err := s.reconciler.ReconcileAccountSchedulingThresholdPolicyIfSnapshotUnchanged(ctx, canonical, expectedGeneration); err != nil {
			slog.Warn("openai_quota_snapshot_threshold_recovery_reconcile_failed", "account_id", canonical.ID, "error", err)
		}
	}
	if canonical.RateLimitedAt != nil && canonical.RateLimitResetAt != nil {
		if _, _, quota429 := parseOpenAICodexQuota429State(canonical.Extra); quota429 {
			if err := s.reconciler.ReconcileOpenAICodexQuotaRateLimitIfSnapshotUnchanged(ctx, canonical, expectedGeneration); err != nil {
				slog.Warn("openai_quota_snapshot_quota_429_recovery_reconcile_failed", "account_id", canonical.ID, "error", err)
			}
		}
	}
}

func (s *OpenAIQuotaSnapshotRefreshService) persistWhamSnapshot(ctx context.Context, accountID int64, identity *Account, updates map[string]any) (bool, error) {
	generation := codexWhamSnapshotGeneration(updates)
	if generation == "" {
		return false, nil
	}
	return s.repo.UpdateOpenAICodexWhamSnapshotIfNewer(ctx, accountID, identity, generation, updates)
}

func (s *OpenAIQuotaSnapshotRefreshService) persistResetCreditSnapshot(
	ctx context.Context,
	accountID int64,
	identity *Account,
	credits *OpenAIRateLimitResetCredits,
	observedAt time.Time,
	incomplete bool,
) error {
	if credits == nil {
		return nil
	}
	fetchedAt := formatCodexWhamSnapshotGeneration(observedAt)
	snapshot := &OpenAIResetCreditSnapshot{
		AvailableCount: credits.AvailableCount,
		Credits:        append([]OpenAIRateLimitResetCreditDetail(nil), credits.Credits...),
		FetchedAt:      fetchedAt,
		Incomplete:     incomplete,
	}
	_, err := s.repo.UpdateOpenAIResetCreditSnapshotIfNewer(ctx, accountID, identity, fetchedAt, snapshot)
	return err
}

func (s *OpenAIQuotaSnapshotRefreshService) tryAcquireLeaderLock(ctx context.Context) (func(), bool, error) {
	lockCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if s.lockCache != nil {
		acquired, err := s.lockCache.TryAcquireLeaderLock(
			lockCtx,
			openAIQuotaSnapshotRefreshLeaderLockKey,
			s.instanceID,
			openAIQuotaSnapshotRefreshLeaderLockTTL,
		)
		if err != nil {
			return nil, false, err
		}
		if !acquired {
			return nil, false, nil
		}
		return func() {
			releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer releaseCancel()
			_ = s.lockCache.ReleaseLeaderLock(releaseCtx, openAIQuotaSnapshotRefreshLeaderLockKey, s.instanceID)
		}, true, nil
	}
	if s.db != nil {
		return tryAcquireDBAdvisoryLockWithError(lockCtx, s.db, hashAdvisoryLockID(openAIQuotaSnapshotRefreshLeaderLockKey))
	}
	return func() {}, true, nil
}
