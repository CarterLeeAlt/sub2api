package service

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
)

// DurableImageUsageRepository commits the frozen money event, receipt and
// platform quota together. It must honor cancellation all the way to SQL.
type DurableImageUsageRepository interface {
	ApplyImageUsage(context.Context, *ImageTaskUsage) (*UsageBillingApplyResult, error)
	LoadImagePlatformQuota(context.Context, int64, string, time.Time, *UserPlatformQuotaCacheEntry) (*ImagePlatformQuota, error)
	PruneImageUsage(context.Context) error
}

func (s *OpenAIGatewayService) PruneImageTaskUsage(ctx context.Context) error {
	if s == nil || s.imageTaskUsageRepo == nil {
		return nil
	}
	return s.imageTaskUsageRepo.PruneImageUsage(ctx)
}

// Base is exclusively ordinary usage mirrored from Redis. Image usage is a
// separate durable component and must never be included in a Redis snapshot.
type ImagePlatformQuota struct {
	Base         *UserPlatformQuotaCacheEntry
	DailyUsage   float64
	WeeklyUsage  float64
	MonthlyUsage float64
}

// SetImageTaskUsageRepository is called during construction, before workers or
// HTTP requests start. The same authority supplies quota admission reads.
func (s *OpenAIGatewayService) SetImageTaskUsageRepository(repo DurableImageUsageRepository) {
	s.imageTaskUsageRepo = repo
	if s.billingCacheService != nil {
		s.billingCacheService.imageTaskUsageRepo = repo
	}
}

func (s *OpenAIGatewayService) RecordImageTaskUsage(ctx context.Context, usage *ImageTaskUsage, keys *APIKeyService) error {
	if usage == nil || usage.Log == nil || usage.Command == nil || usage.Cost == nil {
		return errors.New("incomplete durable image usage")
	}
	if s.imageTaskUsageRepo == nil {
		return errors.New("durable image usage repository is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !usage.SimpleMode && !usage.SimpleModeKeyRateLimitOnly && usage.Command.BalanceCost > 0 && usage.Platform != "" && s.billingCacheService != nil {
		// Establish a shared window before the transaction, including any live
		// ordinary Redis window that has not reached the snapshot flusher yet.
		if _, err := s.billingCacheService.loadDurableImagePlatformQuota(ctx, usage.Command.UserID, usage.Platform); err != nil {
			return err
		}
	}
	result, err := s.imageTaskUsageRepo.ApplyImageUsage(ctx, usage)
	if err != nil {
		return err
	}
	command := usage.Command
	var failures []error
	if !usage.SimpleMode {
		cache := s.billingCacheService
		if cache == nil && (command.BalanceCost > 0 || command.SubscriptionCost > 0 || command.APIKeyRateLimitCost > 0) {
			return errors.New("durable image billing cache invalidator is unavailable")
		}
		if command.BalanceCost > 0 {
			failures = append(failures, cache.InvalidateUserBalance(ctx, command.UserID))
		}
		if command.SubscriptionCost > 0 {
			if usage.Log.GroupID == nil {
				return errors.New("durable subscription usage has no group")
			}
			failures = append(failures, cache.InvalidateSubscription(ctx, command.UserID, *usage.Log.GroupID))
		}
		if command.APIKeyRateLimitCost > 0 {
			failures = append(failures, cache.InvalidateAPIKeyRateLimit(ctx, command.APIKeyID))
		}
		if command.APIKeyQuotaCost > 0 {
			if keys == nil {
				failures = append(failures, errors.New("durable image auth cache invalidator is unavailable"))
			} else {
				failures = append(failures, keys.InvalidateAuthCacheByUserIDStrict(ctx, command.UserID))
			}
		}
	}
	if err := errors.Join(append(failures, ctx.Err())...); err != nil {
		return err
	}
	if s.deferredService != nil {
		s.deferredService.ScheduleLastUsedUpdate(command.AccountID)
	}
	// Notifications are advisory; they do not participate in the durable commit.
	if result != nil && result.Applied && !usage.SimpleMode && !usage.SimpleModeKeyRateLimitOnly && s.balanceNotifyService != nil {
		params := &postUsageBillingParams{Cost: usage.Cost, User: &User{ID: command.UserID},
			Account: &Account{ID: command.AccountID, Type: command.AccountType}, IsSubscriptionBill: usage.SubscriptionBilling}
		if usage.Log.AccountRateMultiplier != nil {
			params.AccountRateMultiplier = *usage.Log.AccountRateMultiplier
		}
		if s.userRepo != nil {
			if user, err := s.userRepo.GetByID(ctx, command.UserID); err == nil {
				params.User = user
			}
		}
		if s.accountRepo != nil {
			if account, err := s.accountRepo.GetByID(ctx, command.AccountID); err == nil {
				params.Account = account
			}
		}
		s.balanceNotifyService.submitUsageNotifications(params, s.billingDeps(), result)
	}
	return nil
}

type platformQuotaWindowCache interface {
	SyncUserPlatformQuotaWindows(context.Context, int64, string, *UserPlatformQuotaCacheEntry, time.Duration, bool) (*UserPlatformQuotaCacheEntry, error)
}

func (s *BillingCacheService) checkDurableImagePlatformQuota(ctx context.Context, userID int64, platform string) error {
	state, err := s.loadDurableImagePlatformQuota(ctx, userID, platform)
	if err != nil {
		// Preserve the existing platform-quota admission outage policy. Durable
		// settlement itself returns the error and remains pending for retry.
		logger.LegacyPrintf("service.billing_cache", "Warning: load platform quota failed user=%d platform=%s: %v (fail-open)", userID, platform, err)
		return nil
	}
	if state == nil || state.Base == nil {
		return nil
	}
	base := state.Base
	if base.DailyLimitUSD != nil && base.DailyUsageUSD+state.DailyUsage >= *base.DailyLimitUSD {
		return withWindowResetsMetadata(ErrUserPlatformDailyQuotaExhausted, nextDailyReset(time.Now()))
	}
	if base.WeeklyLimitUSD != nil && base.WeeklyUsageUSD+state.WeeklyUsage >= *base.WeeklyLimitUSD {
		return withWindowResetsMetadata(ErrUserPlatformWeeklyQuotaExhausted, nextWeeklyReset(time.Now()))
	}
	if base.MonthlyLimitUSD != nil && base.MonthlyUsageUSD+state.MonthlyUsage >= *base.MonthlyLimitUSD {
		return withWindowResetsMetadata(ErrUserPlatformMonthlyQuotaExhausted, nextMonthlyResetFrom(base.MonthlyWindowStart, time.Now()))
	}
	return nil
}

func (s *BillingCacheService) loadDurableImagePlatformQuota(ctx context.Context, userID int64, platform string) (*ImagePlatformQuota, error) {
	var hint *UserPlatformQuotaCacheEntry
	if s.cache != nil {
		var err error
		hint, _, err = s.cache.GetUserPlatformQuotaCache(ctx, userID, platform)
		if err != nil {
			return nil, err
		}
		if hint != nil && hint.SchemaVersion == UserPlatformQuotaCacheSchemaV1 &&
			hint.DailyLimitUSD == nil && hint.WeeklyLimitUSD == nil && hint.MonthlyLimitUSD == nil {
			return nil, nil
		}
	}
	state, err := s.imageTaskUsageRepo.LoadImagePlatformQuota(ctx, userID, platform, time.Now(), hint)
	if err != nil {
		return state, err
	}
	if state == nil || state.Base == nil {
		if s.cache != nil {
			now := time.Now()
			day, week := timezone.StartOfDay(now), timezone.StartOfWeek(now)
			ttl := time.Duration(s.cfg.Billing.UserPlatformQuotaSentinelTTLSeconds) * time.Second
			if ttl <= 0 {
				ttl = time.Hour
			}
			err := s.cache.SetUserPlatformQuotaCache(ctx, userID, platform, &UserPlatformQuotaCacheEntry{
				SchemaVersion: UserPlatformQuotaCacheSchemaV1, DailyWindowStart: &day, WeeklyWindowStart: &week, MonthlyWindowStart: &now,
			}, ttl)
			return nil, err
		}
		return state, nil
	}
	if s.cache != nil {
		windows, ok := s.cache.(platformQuotaWindowCache)
		if !ok {
			return nil, errors.New("platform quota cache does not support durable windows")
		}
		ttl := time.Duration(s.cfg.Billing.UserPlatformQuotaCacheTTLSeconds) * time.Second
		state.Base, err = windows.SyncUserPlatformQuotaWindows(ctx, userID, platform, state.Base, ttl, s.cfg.Database.UserPlatformQuotaFlusherEnabled)
		if err != nil {
			return nil, err
		}
	}
	return state, nil
}
