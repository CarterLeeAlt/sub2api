package service

import (
	"context"
	"fmt"
	"log/slog"
)

// RecoverOpenAIQuotaReset uses the request snapshot, never an account reloaded
// after the upstream response. Replays cannot authorize clearing newer limits.
func (s *RateLimitService) RecoverOpenAIQuotaReset(ctx context.Context, accountID int64, reset *OpenAIQuotaResetResult) (bool, error) {
	if reset == nil || reset.Replayed || reset.Code != "reset" || reset.WindowsReset <= 0 {
		return false, nil
	}
	expected := reset.requestIdentity
	if expected == nil || expected.ID != accountID || !expected.IsOpenAIOAuth() || expected.IsShadow() {
		return false, nil
	}
	repo, ok := s.accountRepo.(OpenAIQuotaResetRecoveryRepository)
	if !ok {
		return false, fmt.Errorf("account repository does not support identity-guarded quota reset recovery")
	}
	applied, err := repo.RecoverOpenAIQuotaResetIfUnchanged(ctx, expected)
	if err != nil || !applied {
		return applied, err
	}
	if expected.Status == StatusError && s.tokenCacheInvalidator != nil {
		if err := s.tokenCacheInvalidator.InvalidateToken(ctx, expected); err != nil {
			slog.Warn("openai_quota_reset_invalidate_token_failed", "account_id", accountID, "error", err)
		}
	}
	if s.tempUnschedCache != nil {
		if err := s.tempUnschedCache.DeleteTempUnsched(ctx, accountID); err != nil {
			slog.Warn("openai_quota_reset_cache_delete_failed", "account_id", accountID, "error", err)
		}
	}
	s.ResetOpenAI403Counter(ctx, accountID)
	s.notifyAccountSchedulingBlockCleared(accountID)
	return true, nil
}
