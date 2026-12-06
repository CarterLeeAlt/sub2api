package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

// lockOpenAIQuotaCredentialOwner keeps a Spark parent's identity stable through
// its child's quota write. The child UPDATE must also compare parent_account_id.
func lockOpenAIQuotaCredentialOwner(ctx context.Context, client sqlQueryer, id int64, expected *service.Account, identity, nulls string) (bool, error) {
	if id == expected.ID {
		return true, nil
	}
	var ownerID int64
	err := scanSingleRow(ctx, client, `SELECT id FROM accounts
		WHERE id=$1 AND deleted_at IS NULL AND platform='openai' AND type='oauth'
		AND parent_account_id IS NULL AND proxy_id IS NOT DISTINCT FROM $4
		AND ($3::jsonb || COALESCE(credentials, '{}'::jsonb)) @> $2::jsonb FOR SHARE`,
		[]any{expected.ID, identity, nulls, expected.ProxyID}, &ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Pad absent identity fields with JSON null before comparing the current row.
// Keep the predicate on the UPDATE tuple itself: a correlated subquery can
// retain the pre-lock snapshot during PostgreSQL EvalPlanQual rechecks.
func marshalOAuthCredentialIdentity(credentials map[string]any) (identity, nulls string, err error) {
	encoded, err := json.Marshal(service.OAuthCredentialIdentity(credentials))
	if err != nil {
		return "", "", err
	}
	defaults, err := json.Marshal(service.OAuthCredentialIdentity(nil))
	if err != nil {
		return "", "", err
	}
	return string(encoded), string(defaults), nil
}

// Only provider changes are merged. A concurrent model/config edit must neither
// be rolled back nor cause a successfully rotated refresh token to be discarded.
func (r *accountRepository) UpdateOAuthCredentialsIfUnchanged(ctx context.Context, expected *service.Account, credentials map[string]any) (bool, error) {
	if scoped := r.accountTransactionScope(ctx); scoped != r {
		return scoped.UpdateOAuthCredentialsIfUnchanged(ctx, expected, credentials)
	}
	patch := map[string]any{}
	subscriptionPatch := map[string]any{}
	subscriptionChanged := false
	for key, value := range credentials {
		previous, existed := expected.Credentials[key]
		changed := !existed || !reflect.DeepEqual(previous, value)
		if expected.Platform == service.PlatformOpenAI && service.IsOpenAISubscriptionCredentialKey(key) {
			subscriptionPatch[key] = value
			subscriptionChanged = subscriptionChanged || changed
		} else if changed {
			patch[key] = value
		}
	}
	deletedKeys := make([]string, 0)
	subscriptionDeletedKeys := make([]string, 0)
	for key := range expected.Credentials {
		if _, exists := credentials[key]; exists {
			continue
		}
		if expected.Platform == service.PlatformOpenAI && service.IsOpenAISubscriptionCredentialKey(key) {
			subscriptionChanged = true
		} else {
			deletedKeys = append(deletedKeys, key)
		}
	}
	subjectChanged := expected.Platform == service.PlatformOpenAI &&
		service.OpenAIAccountSubjectChanged(expected.Credentials, credentials)
	if subjectChanged {
		subscriptionChanged = true
	}
	if expected.Platform == service.PlatformOpenAI && subscriptionChanged {
		for _, subKey := range service.OpenAISubscriptionCredentialKeys() {
			if _, exists := credentials[subKey]; !exists {
				subscriptionDeletedKeys = append(subscriptionDeletedKeys, subKey)
			}
		}
	} else {
		clear(subscriptionPatch)
	}
	sort.Strings(deletedKeys)
	sort.Strings(subscriptionDeletedKeys)
	identity, nulls, err := marshalOAuthCredentialIdentity(expected.Credentials)
	if err != nil {
		return false, err
	}
	payload, err := json.Marshal(patch)
	if err != nil {
		return false, err
	}
	subscriptionPayload, err := json.Marshal(subscriptionPatch)
	if err != nil {
		return false, err
	}
	schedule, err := json.Marshal(expected.Credentials["subscription_next_check_at"])
	if err != nil {
		return false, err
	}
	var checkedSecond *time.Time
	var checkedNanosecond int
	if value, ok := subscriptionPatch["subscription_checked_at"].(string); ok && value != expected.GetCredential("subscription_checked_at") {
		if checkedAt, err := time.Parse(time.RFC3339, value); err == nil {
			second := checkedAt.UTC().Truncate(time.Second)
			checkedSecond, checkedNanosecond = &second, checkedAt.Nanosecond()
		}
	}
	key := service.OpenAIUpstreamHealthExtraKey
	if expected.Platform == service.PlatformAnthropic {
		key = service.ClaudeOAuthStateKey
	}
	// Compare the current UPDATE tuple after any lock wait. Silent datetime
	// parsing treats malformed stored dates as absent. Compare fractional seconds
	// separately to preserve RFC3339 precision beyond PostgreSQL's timestamp type.
	// An unchanged schedule is the tiebreaker for equal observation times; subject
	// changes always replace the prior workspace/user's subscription metadata.
	result, err := r.sql.ExecContext(ctx, `WITH changed AS (
	 UPDATE accounts SET credentials=(CASE
	   WHEN ($10::jsonb <> '{}'::jsonb OR cardinality($11::text[]) > 0) AND ($15::boolean OR CASE
	     WHEN $12::timestamptz IS NULL THEN COALESCE(credentials->'subscription_next_check_at', 'null'::jsonb) = $14::jsonb
	     ELSE COALESCE(($12::timestamptz, $13::integer, COALESCE(credentials->'subscription_next_check_at', 'null'::jsonb) = $14::jsonb) > (
	       (jsonb_path_query_first(to_jsonb(replace(regexp_replace(
	         substring(credentials->>'subscription_checked_at' from '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:[.,][0-9]+)?(?:Z|[+-][0-9]{2}:[0-9]{2})$'),
	         '[.,][0-9]+', ''), 'Z', '+00:00')), '$.datetime()', '{}', true) #>> '{}')::timestamptz,
	       COALESCE(rpad(substring(credentials->>'subscription_checked_at' from '[.,]([0-9]+)'), 9, '0')::integer, 0), false
	     ), true)
	   END) THEN (COALESCE(credentials,'{}'::jsonb) - $11::text[]) || (CASE
	     WHEN NOT $15::boolean
	       AND COALESCE($10::jsonb->>'subscription_expires_source', '') = 'entitlement_expires_at'
	       AND COALESCE(credentials->>'subscription_expires_source', '') IN ('subscriptions_active_until', 'entitlement_renews_at')
	       AND COALESCE(credentials->>'plan_type', '') = COALESCE($10::jsonb->>'plan_type', COALESCE(credentials->>'plan_type', ''))
	     THEN $10::jsonb - ARRAY['subscription_expires_at','subscription_expires_source','subscription_checked_at']
	     ELSE $10::jsonb
	   END)
	   ELSE COALESCE(credentials,'{}'::jsonb) END - $9::text[]) || $2::jsonb,
	 temp_unschedulable_until=CASE WHEN extra->$7->>'kind'='auth_refresh_required'
	   AND temp_unschedulable_reason='OAuth 401: ' || (extra->$7->>'message') THEN NULL ELSE temp_unschedulable_until END,
	 temp_unschedulable_reason=CASE WHEN extra->$7->>'kind'='auth_refresh_required'
	   AND temp_unschedulable_reason='OAuth 401: ' || (extra->$7->>'message') THEN NULL ELSE temp_unschedulable_reason END,
	 extra=COALESCE(extra,'{}'::jsonb)-$7, updated_at=NOW()
	 WHERE id=$1 AND deleted_at IS NULL AND platform=$4 AND type=$5 AND parent_account_id IS NULL
	 AND proxy_id IS NOT DISTINCT FROM $6
	 AND ($8::jsonb || COALESCE(credentials,'{}'::jsonb)) @> $3::jsonb
	 RETURNING id
	) INSERT INTO scheduler_outbox(event_type,account_id,payload) SELECT 'account_changed',id,'{}'::jsonb FROM changed`,
		expected.ID, string(payload), identity, expected.Platform, expected.Type, expected.ProxyID, key, nulls, pq.Array(deletedKeys),
		string(subscriptionPayload), pq.Array(subscriptionDeletedKeys), checkedSecond, checkedNanosecond, string(schedule), subjectChanged)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err == nil && n > 0 {
		r.syncSchedulerAccountSnapshotDetached(ctx, expected.ID)
	}
	return n > 0, err
}

func (r *accountRepository) SaveOAuthAuthenticationState(ctx context.Context, expected *service.Account, state service.OpenAIUpstreamHealth, until time.Time) (bool, error) {
	identity, nulls, err := marshalOAuthCredentialIdentity(expected.Credentials)
	if err != nil {
		return false, err
	}
	payload, err := json.Marshal(state)
	if err != nil {
		return false, err
	}
	key := service.OpenAIUpstreamHealthExtraKey
	if expected.Platform == service.PlatformAnthropic {
		key = service.ClaudeOAuthStateKey
	}
	result, err := r.sql.ExecContext(ctx, `WITH changed AS (
	 UPDATE accounts SET extra=jsonb_set(COALESCE(extra,'{}'::jsonb),ARRAY[$7],$3::jsonb),
	 status=CASE WHEN $8='auth_invalid' THEN 'error' ELSE status END,
	 error_message=CASE WHEN $8='auth_invalid' THEN $9 ELSE error_message END,
	 temp_unschedulable_until=CASE WHEN $8='auth_refresh_required' THEN GREATEST(temp_unschedulable_until,$10) ELSE temp_unschedulable_until END,
	 temp_unschedulable_reason=CASE WHEN $8='auth_refresh_required' AND (temp_unschedulable_until IS NULL OR temp_unschedulable_until<=$10) THEN 'OAuth 401: ' || $9 ELSE temp_unschedulable_reason END,
	 updated_at=NOW()
	 WHERE id=$1 AND deleted_at IS NULL AND platform=$4 AND type=$5 AND parent_account_id IS NULL
	 AND proxy_id IS NOT DISTINCT FROM $6
	 AND ($11::jsonb || COALESCE(credentials,'{}'::jsonb)) @> $2::jsonb
	 AND ($8='auth_invalid' OR COALESCE(extra->$7->>'kind','')<>'auth_invalid')
	 RETURNING id
	) INSERT INTO scheduler_outbox(event_type,account_id,payload) SELECT 'account_changed',id,'{}'::jsonb FROM changed`, expected.ID, identity, string(payload), expected.Platform, expected.Type, expected.ProxyID, key, state.Kind, state.Message, until, nulls)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err == nil && n > 0 {
		r.syncSchedulerAccountSnapshotDetached(ctx, expected.ID)
	}
	return n > 0, err
}
