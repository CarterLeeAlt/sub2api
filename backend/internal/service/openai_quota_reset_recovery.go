package service

import (
	"context"
	"fmt"
	"log/slog"
)

// OpenAIQuotaResetRecoveryScope restricts post-reset runtime recovery so a
// single-window credit redemption does not prematurely clear an active 429 or
// threshold pause belonging to the other (non-reset) window.
type OpenAIQuotaResetRecoveryScope struct {
	ClearRateLimit   bool
	ClearTempUnsched bool
}

type OpenAIQuotaResetScopedRecoveryRepository interface {
	RecoverOpenAIQuotaResetScopedIfUnchanged(ctx context.Context, expected *Account, scope OpenAIQuotaResetRecoveryScope) (bool, error)
}

func resolveOpenAIQuotaResetRecoveryScope(expected *Account, reset *OpenAIQuotaResetResult) OpenAIQuotaResetRecoveryScope {
	scope := OpenAIQuotaResetRecoveryScope{ClearRateLimit: true, ClearTempUnsched: true}
	if expected == nil || reset == nil {
		return scope
	}
	resetWindows := reset.resetWindows
	if resetWindows == "" {
		resetWindows = inferResetWindowsFromPreResetSnapshot(expected, reset.WindowsReset)
	}
	coversWindow := func(window string) bool {
		if resetWindows == "" {
			// 单窗重置且无法从重置前快照唯一归属时保守不误清，交由随后的权威 WHAM 刷新精准解除。
			return reset.WindowsReset >= 2
		}
		if window == "all" {
			return openAICreditResetWindowSetContains(resetWindows, "5h") && openAICreditResetWindowSetContains(resetWindows, "7d")
		}
		return openAICreditResetWindowSetContains(resetWindows, window)
	}
	if state, _, ok := parseOpenAICodexQuota429State(expected.Extra); ok && (state.Window == "5h" || state.Window == "7d" || state.Window == "all") {
		if !coversWindow(state.Window) {
			scope.ClearRateLimit = false
		}
	}
	if IsAccountSchedulingThresholdReason(expected.TempUnschedulableReason) {
		if reason, ok := parseTempUnschedReasonPayload(expected.TempUnschedulableReason); ok && (reason.Window == "5h" || reason.Window == "7d") {
			if !coversWindow(reason.Window) {
				scope.ClearTempUnsched = false
			}
		}
	}
	return scope
}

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
	scope := resolveOpenAIQuotaResetRecoveryScope(expected, reset)
	if !scope.ClearRateLimit && !scope.ClearTempUnsched && expected.Status != StatusError {
		// 单窗重置未覆盖当前阻塞窗口（或归属待 WHAM 确认）：不做空写也不虚报已恢复。
		return false, nil
	}
	var (
		applied bool
		err     error
	)
	if scopedRepo, ok := s.accountRepo.(OpenAIQuotaResetScopedRecoveryRepository); ok {
		applied, err = scopedRepo.RecoverOpenAIQuotaResetScopedIfUnchanged(ctx, expected, scope)
	} else if repo, ok := s.accountRepo.(OpenAIQuotaResetRecoveryRepository); ok {
		applied, err = repo.RecoverOpenAIQuotaResetIfUnchanged(ctx, expected)
	} else {
		return false, fmt.Errorf("account repository does not support identity-guarded quota reset recovery")
	}
	if err != nil || !applied {
		return applied, err
	}
	if expected.Status == StatusError && s.tokenCacheInvalidator != nil {
		if err := s.tokenCacheInvalidator.InvalidateToken(ctx, expected); err != nil {
			slog.Warn("openai_quota_reset_invalidate_token_failed", "account_id", accountID, "error", err)
		}
	}
	if scope.ClearTempUnsched && s.tempUnschedCache != nil {
		if err := s.tempUnschedCache.DeleteTempUnsched(ctx, accountID); err != nil {
			slog.Warn("openai_quota_reset_cache_delete_failed", "account_id", accountID, "error", err)
		}
	}
	if scope.ClearRateLimit {
		s.ResetOpenAI403Counter(ctx, accountID)
	}
	if scope.ClearRateLimit && scope.ClearTempUnsched {
		s.notifyAccountSchedulingBlockCleared(accountID)
	}
	return true, nil
}
