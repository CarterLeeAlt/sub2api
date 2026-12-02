package repository

import (
	"context"
	"encoding/json"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func (r *accountRepository) RecoverOpenAIQuotaResetIfUnchanged(ctx context.Context, expected *service.Account) (bool, error) {
	return r.RecoverOpenAIQuotaResetScopedIfUnchanged(ctx, expected, service.OpenAIQuotaResetRecoveryScope{
		ClearRateLimit:   true,
		ClearTempUnsched: true,
	})
}

func (r *accountRepository) RecoverOpenAIQuotaResetScopedIfUnchanged(ctx context.Context, expected *service.Account, scope service.OpenAIQuotaResetRecoveryScope) (bool, error) {
	if expected == nil || expected.ID <= 0 || !expected.IsOpenAIOAuth() || expected.IsShadow() {
		return false, nil
	}
	if scoped := r.accountTransactionScope(ctx); scoped != r {
		return scoped.RecoverOpenAIQuotaResetScopedIfUnchanged(ctx, expected, scope)
	}
	identity, nulls, err := marshalOAuthCredentialIdentity(expected.Credentials)
	if err != nil {
		return false, err
	}
	state, err := json.Marshal(map[string]any{
		"model_rate_limits":                       expected.Extra["model_rate_limits"],
		"antigravity_quota_scopes":                expected.Extra["antigravity_quota_scopes"],
		service.OpenAICodexRateLimitStateExtraKey: expected.Extra[service.OpenAICodexRateLimitStateExtraKey],
		service.OpenAIUpstreamHealthExtraKey:      expected.Extra[service.OpenAIUpstreamHealthExtraKey],
	})
	if err != nil {
		return false, err
	}
	// The identity predicate is on the updated tuple so PostgreSQL rechecks it
	// after a concurrent writer releases its row lock. Outbox insertion is part
	// of this statement and occurs only for an accepted recovery.
	result, err := r.sql.ExecContext(ctx, `WITH updated AS (
		UPDATE accounts SET
			status=CASE WHEN status='error' THEN 'active' ELSE status END,
			error_message=CASE WHEN status='error' THEN '' ELSE error_message END,
			rate_limited_at=CASE WHEN $16 THEN NULL ELSE rate_limited_at END,
			rate_limit_reset_at=CASE WHEN $16 THEN NULL ELSE rate_limit_reset_at END,
			overload_until=CASE WHEN $16 THEN NULL ELSE overload_until END,
			temp_unschedulable_until=CASE WHEN $17 THEN NULL ELSE temp_unschedulable_until END,
			temp_unschedulable_reason=CASE WHEN $17 THEN NULL ELSE temp_unschedulable_reason END,
			extra=CASE WHEN $16
				THEN COALESCE(extra,'{}'::jsonb) - 'model_rate_limits' - 'antigravity_quota_scopes' - $13::text
				ELSE COALESCE(extra,'{}'::jsonb) - 'antigravity_quota_scopes'
			END,
			updated_at=NOW()
		WHERE id=$1 AND deleted_at IS NULL AND platform='openai' AND type='oauth' AND parent_account_id IS NULL
			AND ($3::jsonb || COALESCE(credentials,'{}'::jsonb)) @> $2::jsonb
			AND proxy_id IS NOT DISTINCT FROM $4
			AND status=$5 AND COALESCE(error_message,'')=$6
			AND rate_limited_at IS NOT DISTINCT FROM $7 AND rate_limit_reset_at IS NOT DISTINCT FROM $8
			AND overload_until IS NOT DISTINCT FROM $9 AND temp_unschedulable_until IS NOT DISTINCT FROM $10
			AND COALESCE(temp_unschedulable_reason,'')=$11
			AND jsonb_build_object('model_rate_limits',extra->'model_rate_limits',
				'antigravity_quota_scopes',extra->'antigravity_quota_scopes',
				$13::text,extra->$13::text,$14::text,extra->$14::text)=$12::jsonb
		RETURNING id
	) INSERT INTO scheduler_outbox(event_type,account_id,payload)
		SELECT $15,id,NULL FROM updated`, expected.ID, identity, nulls, expected.ProxyID,
		expected.Status, expected.ErrorMessage, expected.RateLimitedAt, expected.RateLimitResetAt,
		expected.OverloadUntil, expected.TempUnschedulableUntil, expected.TempUnschedulableReason, string(state),
		service.OpenAICodexRateLimitStateExtraKey, service.OpenAIUpstreamHealthExtraKey, service.SchedulerOutboxEventAccountChanged,
		scope.ClearRateLimit, scope.ClearTempUnsched)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err == nil && n > 0 {
		r.syncSchedulerAccountSnapshot(ctx, expected.ID)
	}
	return n > 0, err
}
