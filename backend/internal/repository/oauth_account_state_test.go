//go:build unit

package repository

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"sort"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/migrate"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func oauthStateTestRepository(t *testing.T) (*accountRepository, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("SCOPED_ADMIN_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated SCOPED_ADMIN_TEST_DSN")
	}
	base, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	name := fmt.Sprintf("oauth_state_%d", time.Now().UnixNano())
	_, err = base.Exec(`CREATE SCHEMA ` + name)
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn+" search_path="+name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(); _, _ = base.Exec(`DROP SCHEMA ` + name + ` CASCADE`); _ = base.Close() })
	driver := entsql.OpenDB(dialect.Postgres, db)
	client := dbent.NewClient(dbent.Driver(driver))
	require.NoError(t, migrate.Create(context.Background(), migrate.NewSchema(driver), []*schema.Table{migrate.ProxiesTable, migrate.AccountsTable, migrate.GroupsTable, migrate.AccountGroupsTable}, migrate.WithForeignKeys(false)))
	_, err = db.Exec(`CREATE TABLE scheduler_outbox(id BIGSERIAL PRIMARY KEY,event_type TEXT,account_id BIGINT,group_id BIGINT,payload JSONB,dedup_key TEXT,created_at TIMESTAMPTZ DEFAULT NOW());CREATE UNIQUE INDEX oauth_outbox_dedup ON scheduler_outbox(dedup_key) WHERE dedup_key IS NOT NULL`)
	require.NoError(t, err)
	return newAccountRepositoryWithSQL(client, db, nil), db
}

func TestOAuthStatePostgresRotationAndRecovery(t *testing.T) {
	for _, platform := range []string{service.PlatformOpenAI, service.PlatformAnthropic} {
		t.Run(platform, func(t *testing.T) {
			repo, db := oauthStateTestRepository(t)
			ctx := context.Background()
			a := &service.Account{Name: platform, Platform: platform, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"access_token": "old", "refresh_token": "refresh"}}
			require.NoError(t, repo.Create(ctx, a))
			read := func() *service.Account { got, err := repo.GetByID(ctx, a.ID); require.NoError(t, err); return got }
			old := read()
			state := service.OpenAIUpstreamHealth{Kind: "auth_refresh_required", Source: "gateway", Message: "expired", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano)}
			applied, err := repo.SaveOAuthAuthenticationState(ctx, old, state, time.Now().Add(time.Hour))
			require.NoError(t, err)
			require.True(t, applied)
			require.NotNil(t, read().TempUnschedulableUntil)
			// Non-identity edits must survive a concurrent successful token rotation.
			_, err = db.Exec(`UPDATE accounts SET credentials=credentials || '{"model_mapping":{"alias":"latest"}}'::jsonb WHERE id=$1`, a.ID)
			require.NoError(t, err)
			rotated := maps.Clone(old.Credentials)
			rotated["access_token"], rotated["refresh_token"] = "new", "new-refresh"
			if platform == service.PlatformOpenAI {
				applied, err = repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, old.ID, old.Credentials, old.ProxyID, rotated)
			} else {
				applied, err = repo.UpdateOAuthCredentialsIfUnchanged(ctx, old, rotated)
			}
			require.NoError(t, err)
			require.True(t, applied)
			require.Nil(t, read().TempUnschedulableUntil)
			require.Empty(t, read().TempUnschedulableReason)
			require.NotContains(t, read().Extra, service.OpenAIUpstreamHealthExtraKey)
			require.Equal(t, "new", read().GetCredential("access_token"))
			require.Equal(t, "latest", read().GetMappedModel("alias"))
			state.Kind = "auth_invalid"
			applied, err = repo.SaveOAuthAuthenticationState(ctx, old, state, time.Time{})
			require.NoError(t, err)
			require.False(t, applied, "late failure cannot disable rotated credentials")
			require.Equal(t, service.StatusActive, read().Status)
		})
	}
}

func TestOAuthStatePostgresConcurrentReauthorization(t *testing.T) {
	for _, platform := range []string{service.PlatformOpenAI, service.PlatformAnthropic} {
		for _, operation := range []string{"rotate", "reject", "reset-recovery"} {
			if operation == "reset-recovery" && platform != service.PlatformAnthropic {
				continue
			}
			t.Run(platform+"/"+operation, func(t *testing.T) {
				repo, db := oauthStateTestRepository(t)
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				a := &service.Account{Name: "concurrent", Platform: platform, Type: service.AccountTypeOAuth, Status: service.StatusActive, Credentials: map[string]any{"access_token": "old", "refresh_token": "refresh"}}
				require.NoError(t, repo.Create(ctx, a))
				if operation == "reset-recovery" {
					require.NoError(t, repo.SetRateLimited(ctx, a.ID, time.Now().Add(time.Hour)))
				}
				old, err := repo.GetByID(ctx, a.ID)
				require.NoError(t, err)
				tx, err := db.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() {
					if err := tx.Rollback(); err != nil && err != sql.ErrTxDone {
						t.Errorf("rollback account state transaction: %v", err)
					}
				}()
				_, err = tx.ExecContext(ctx, `UPDATE accounts SET credentials=credentials || '{"access_token":"reauthorized","refresh_token":"reauthorized-refresh"}'::jsonb WHERE id=$1`, a.ID)
				require.NoError(t, err)
				type result struct {
					applied bool
					err     error
				}
				done := make(chan result, 1)
				go func() {
					var applied bool
					var err error
					switch operation {
					case "rotate":
						if platform == service.PlatformOpenAI {
							applied, err = repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, old.ID, old.Credentials, old.ProxyID, map[string]any{"access_token": "late", "refresh_token": "late-refresh"})
						} else {
							applied, err = repo.UpdateOAuthCredentialsIfUnchanged(ctx, old, map[string]any{"access_token": "late", "refresh_token": "late-refresh"})
						}
					case "reset-recovery":
						applied, err = repo.RecoverClaudeReset(ctx, old, service.ClaudeResetRecovery{ClearGlobal: true, Cleared: []string{"five_hour", "seven_day"}})
					default:
						applied, err = repo.SaveOAuthAuthenticationState(ctx, old, service.OpenAIUpstreamHealth{Kind: "auth_invalid", Message: "late rejection"}, time.Time{})
					}
					done <- result{applied, err}
				}()
				// Observe the competing UPDATE waiting on the real PostgreSQL row lock.
				require.Eventually(t, func() bool {
					var waiting bool
					err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'WITH changed AS (%')`).Scan(&waiting)
					return err == nil && waiting
				}, 3*time.Second, 10*time.Millisecond)
				require.NoError(t, tx.Commit())
				got := <-done
				require.NoError(t, got.err)
				require.False(t, got.applied)
				current, err := repo.GetByID(ctx, a.ID)
				require.NoError(t, err)
				require.Equal(t, "reauthorized", current.GetCredential("access_token"))
				require.Equal(t, service.StatusActive, current.Status)
				if operation == "reset-recovery" {
					require.NotNil(t, current.RateLimitResetAt)
				}
			})
		}
	}
}

func TestOAuthStatePostgresIdentityFieldPresence(t *testing.T) {
	repo, db := oauthStateTestRepository(t)
	ctx := context.Background()
	for _, mutation := range []string{
		`credentials || '{"organization_id":"new-org"}'::jsonb`,
		`credentials - 'access_token'`,
	} {
		a := &service.Account{Name: "presence", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Credentials: map[string]any{"access_token": "old", "refresh_token": "refresh"}}
		require.NoError(t, repo.Create(ctx, a))
		old, err := repo.GetByID(ctx, a.ID)
		require.NoError(t, err)
		_, err = db.Exec(`UPDATE accounts SET credentials=`+mutation+` WHERE id=$1`, a.ID)
		require.NoError(t, err)
		applied, err := repo.SaveOAuthAuthenticationState(ctx, old, service.OpenAIUpstreamHealth{Kind: "auth_invalid"}, time.Time{})
		require.NoError(t, err)
		require.False(t, applied, "adding or removing an identity field invalidates the snapshot")
	}
}

func TestUpdateOpenAISubscriptionStatePostgres(t *testing.T) {
	repo, db := oauthStateTestRepository(t)
	ctx := t.Context()
	account := &service.Account{Name: "subscription", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Credentials: map[string]any{
		"access_token": "old-access", "refresh_token": "refresh", "id_token": "identity", "_token_version": 7,
		"expires_at": "2026-12-20T00:00:00Z", "workspace_role": "account-owner", "workspace_structure": "workspace", "plan_type": "free",
	}}
	require.NoError(t, repo.Create(ctx, account))
	before, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	for _, key := range []string{"access_token", "refresh_token", "id_token", "_token_version", "expires_at", "status", "error_message"} {
		_, err := repo.UpdateOpenAISubscriptionState(ctx, before.ID, before, map[string]any{key: "forbidden"}, nil)
		require.ErrorContains(t, err, key)
		_, err = repo.UpdateOpenAISubscriptionState(ctx, before.ID, before, nil, []string{key})
		require.ErrorContains(t, err, key)
	}
	_, err = db.ExecContext(ctx, `UPDATE accounts SET credentials=credentials || '{"model_mapping":{"alias":"current"}}'::jsonb WHERE id=$1`, before.ID)
	require.NoError(t, err)
	updates := map[string]any{
		"subscription_will_renew": false, "subscription_expires_at": "2026-12-27T00:00:00+00:00", "workspace_structure": "personal",
		"subscription_next_check_at": "2026-12-07T00:00:00Z", "plan_type": "plus",
	}
	applied, err := repo.UpdateOpenAISubscriptionState(ctx, before.ID, before, updates, []string{"workspace_role", "workspace_structure"})
	require.NoError(t, err)
	require.True(t, applied)
	after, err := repo.GetByID(ctx, before.ID)
	require.NoError(t, err)
	require.Equal(t, service.OAuthCredentialIdentity(before.Credentials), service.OAuthCredentialIdentity(after.Credentials))
	require.Equal(t, "plus", after.GetCredential("plan_type"))
	require.Equal(t, before.GetCredential("expires_at"), after.GetCredential("expires_at"))
	require.Equal(t, before.Status, after.Status)
	require.Equal(t, before.ErrorMessage, after.ErrorMessage)
	require.Equal(t, "current", after.GetMappedModel("alias"))
	require.Equal(t, "personal", after.GetCredential("workspace_structure"))
	require.NotContains(t, after.Credentials, "workspace_role")
	require.Equal(t, false, after.Credentials["subscription_will_renew"])
	require.Equal(t, "2026-12-27T00:00:00+00:00", after.GetCredential("subscription_expires_at"))

	applied, err = repo.UpdateOpenAISubscriptionState(ctx, before.ID, before, nil, []string{"subscription_expires_at"})
	require.NoError(t, err)
	require.False(t, applied, "the newer subscription schedule must win")
	_, err = db.ExecContext(ctx, `UPDATE accounts SET credentials=credentials || '{"access_token":"new-access"}'::jsonb WHERE id=$1`, before.ID)
	require.NoError(t, err)
	applied, err = repo.UpdateOpenAISubscriptionState(ctx, after.ID, after, nil, []string{"subscription_expires_at"})
	require.NoError(t, err)
	require.False(t, applied, "the newer OAuth identity must win")
}

func TestOAuthStatePostgresRotationPreservesNewerSubscription(t *testing.T) {
	repo, db := oauthStateTestRepository(t)
	for _, tc := range []struct {
		name, storedCheck, incomingCheck string
		newSchedule, preserve            bool
	}{
		{"older success", "2026-12-06T08:00:00.000000001+08:00", "2026-12-06T00:00:00Z", true, true},
		{"equal success on stale schedule", "2026-12-06T08:00:00.123456789+08:00", "2026-12-06T00:00:00.123456789Z", true, true},
		{"equal success on current schedule", "2026-12-06T08:00:00.123456789+08:00", "2026-12-06T00:00:00.123456789Z", false, false},
		{"newer success by one nanosecond", "2026-12-06T08:00:00.123456789+08:00", "2026-12-06T00:00:00.123456790Z", true, false},
		{"missing stored check", "", "2026-12-06T00:00:00Z", true, false},
		{"invalid stored check", "2026-02-30T08:00:00+08:00", "2026-12-06T00:00:00Z", true, false},
		{"failure on stale schedule", "2026-12-06T00:00:00Z", "", true, true},
		{"failure with no stored check and stale schedule", "", "", true, true},
		{"failure on current schedule", "2026-12-06T00:00:00Z", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			const schedule = "2026-12-06T01:00:00Z"
			account := &service.Account{Name: tc.name, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Credentials: map[string]any{
				"access_token": "old", "refresh_token": "old-refresh", "plan_type": "team", "workspace_role": "account-owner", "subscription_next_check_at": schedule,
				"subscription_will_renew": true,
			}}
			if tc.storedCheck != "" {
				account.Credentials["subscription_checked_at"] = "2026-12-05T00:00:00Z"
			}
			require.NoError(t, repo.Create(ctx, account))
			before, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			tx, err := repo.client.Tx(ctx)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			sweepSchedule := schedule
			if tc.newSchedule {
				sweepSchedule = "2026-12-07T00:00:00Z"
			}
			sweep := map[string]any{
				"plan_type": "plus", "workspace_role": "account-member", "subscription_next_check_at": sweepSchedule,
				"subscription_check_status": "ok", "subscription_expires_at": "2026-12-30T00:00:00Z", "subscription_will_renew": false,
			}
			if tc.storedCheck != "" {
				sweep["subscription_checked_at"] = tc.storedCheck
			}
			applied, err := repo.UpdateOpenAISubscriptionState(dbent.NewTxContext(ctx, tx), account.ID, before, sweep, nil)
			require.NoError(t, err)
			require.True(t, applied)

			rotation := maps.Clone(before.Credentials)
			rotation["access_token"], rotation["refresh_token"] = "rotated", "rotated-refresh"
			rotation["plan_type"], rotation["subscription_next_check_at"] = "pro", "2026-12-06T06:00:00Z"
			rotation["subscription_check_status"] = "failed"
			delete(rotation, "workspace_role")
			if tc.incomingCheck != "" {
				rotation["subscription_checked_at"], rotation["subscription_check_status"] = tc.incomingCheck, "ok"
			}
			type result struct {
				applied bool
				err     error
			}
			done := make(chan result, 1)
			go func() {
				applied, err := repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, account.ID, before.Credentials, before.ProxyID, rotation)
				done <- result{applied, err}
			}()
			require.Eventually(t, func() bool {
				var waiting bool
				err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'WITH changed AS (%')`).Scan(&waiting)
				return err == nil && waiting
			}, 3*time.Second, 10*time.Millisecond)
			require.NoError(t, tx.Commit())
			got := <-done
			require.NoError(t, got.err)
			require.True(t, got.applied)
			current, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, "rotated", current.GetCredential("access_token"))
			require.Equal(t, "rotated-refresh", current.GetCredential("refresh_token"))
			if tc.preserve {
				for key, value := range sweep {
					require.Equal(t, value, current.Credentials[key], key)
				}
			} else {
				require.Equal(t, rotation["plan_type"], current.Credentials["plan_type"])
				require.Equal(t, rotation["subscription_next_check_at"], current.Credentials["subscription_next_check_at"])
				require.Equal(t, rotation["subscription_check_status"], current.Credentials["subscription_check_status"])
				require.Equal(t, true, current.Credentials["subscription_will_renew"], "the winning refresh restores its baseline-equal field")
				require.NotContains(t, current.Credentials, "workspace_role")
			}
		})
	}
}

type subscriptionSchedulerCache struct {
	service.SchedulerCache
	updates chan *service.Account
}

func (c *subscriptionSchedulerCache) SetAccount(_ context.Context, account *service.Account) error {
	c.updates <- account
	return nil
}

func TestUpdateOpenAISubscriptionStatePostgresPlanOutbox(t *testing.T) {
	repo, db := oauthStateTestRepository(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	account := &service.Account{Name: "outbox", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive,
		Credentials: map[string]any{"access_token": "token", "plan_type": "plus"}}
	require.NoError(t, repo.Create(ctx, account))
	before, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	count := func() int {
		var count int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM scheduler_outbox WHERE account_id=$1`, before.ID).Scan(&count))
		return count
	}
	baseline := count()
	cache := &subscriptionSchedulerCache{updates: make(chan *service.Account, 4)}
	repo.schedulerCache = cache
	tx, err := repo.client.Tx(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	updates := map[string]any{"plan_type": "pro"}
	applied, err := repo.UpdateOpenAISubscriptionState(dbent.NewTxContext(ctx, tx), before.ID, before, updates, nil)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, baseline, count(), "the event remains invisible before commit")
	select {
	case <-cache.updates:
		t.Fatal("scheduler cache updated before commit")
	default:
	}
	type result struct {
		applied bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		applied, err := repo.UpdateOpenAISubscriptionState(ctx, before.ID, before, updates, nil)
		done <- result{applied, err}
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'WITH previous AS (%')`).Scan(&waiting)
		return err == nil && waiting
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, tx.Commit())
	second := <-done
	require.NoError(t, second.err)
	require.True(t, second.applied, "the unchanged schedule still permits a metadata update")
	require.Equal(t, baseline+1, count(), "the waiter must compare against the committed plan")
	var eventType, payload string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT event_type,payload FROM scheduler_outbox WHERE account_id=$1 ORDER BY id DESC LIMIT 1`, before.ID).Scan(&eventType, &payload))
	require.Equal(t, service.SchedulerOutboxEventAccountChanged, eventType)
	require.JSONEq(t, `{}`, payload)
	select {
	case snapshot := <-cache.updates:
		require.Equal(t, "pro", snapshot.GetCredential("plan_type"))
	case <-ctx.Done():
		t.Fatal("scheduler cache did not receive the committed plan")
	}

	_, err = db.ExecContext(ctx, `ALTER TABLE scheduler_outbox ADD CONSTRAINT reject_new_events CHECK (false) NOT VALID`)
	require.NoError(t, err)
	applied, err = repo.UpdateOpenAISubscriptionState(ctx, before.ID, before, map[string]any{"subscription_check_status": "ok"}, nil)
	require.NoError(t, err, "metadata-only updates must not attempt an outbox insert")
	require.True(t, applied)
	applied, err = repo.UpdateOpenAISubscriptionState(ctx, before.ID, before, nil, []string{"plan_type"})
	require.ErrorContains(t, err, "reject_new_events")
	require.False(t, applied)
	after, err := repo.GetByID(ctx, before.ID)
	require.NoError(t, err)
	require.Equal(t, "pro", after.GetCredential("plan_type"), "outbox failure rolls back the plan update")
	require.Equal(t, baseline+1, count())
}

func TestClaudeResetPostgresRecovery(t *testing.T) {
	repo, _ := oauthStateTestRepository(t)
	ctx := context.Background()
	a := &service.Account{Name: "reset", Platform: service.PlatformAnthropic, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Credentials: map[string]any{"access_token": "token", "refresh_token": "refresh"}, Extra: map[string]any{"session_window_utilization": 1.0, "passive_usage_7d_utilization": 1.0}}
	require.NoError(t, repo.Create(ctx, a))
	require.NoError(t, repo.SetRateLimited(ctx, a.ID, time.Now().Add(time.Hour)))
	limited, err := repo.GetByID(ctx, a.ID)
	require.NoError(t, err)
	recovery := service.ClaudeResetRecovery{ClearGlobal: true, Cleared: []string{"five_hour", "seven_day"}}
	applied, err := repo.RecoverClaudeReset(ctx, limited, recovery)
	require.NoError(t, err)
	require.True(t, applied)
	current, err := repo.GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.Nil(t, current.RateLimitResetAt)
	require.Equal(t, float64(0), current.Extra["session_window_utilization"])
	require.NoError(t, repo.SetRateLimited(ctx, a.ID, time.Now().Add(2*time.Hour)))
	applied, err = repo.RecoverClaudeReset(ctx, limited, recovery)
	require.NoError(t, err)
	require.False(t, applied, "late reset recovery cannot erase a newer limit")
}

type captureOAuthStateExec struct {
	query string
	args  []any
}

type captureOAuthStateResult int64

func (r captureOAuthStateResult) LastInsertId() (int64, error) { return 0, nil }
func (r captureOAuthStateResult) RowsAffected() (int64, error) { return int64(r), nil }

func (c *captureOAuthStateExec) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	c.query = query
	c.args = append([]any(nil), args...)
	return captureOAuthStateResult(1), nil
}

func (c *captureOAuthStateExec) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, sql.ErrNoRows
}

func TestUpdateOAuthCredentialsIfUnchanged_PropagatesDeletedKeys(t *testing.T) {
	exec := &captureOAuthStateExec{}
	repo := &accountRepository{sql: exec}
	expected := &service.Account{
		ID:       42,
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":            "old-at",
			"refresh_token":           "old-rt",
			"plan_type":               "plus",
			"subscription_expires_at": "2099-01-01T00:00:00Z",
		},
	}
	next := map[string]any{
		"access_token":  "new-at",
		"refresh_token": "new-rt",
		"plan_type":     "team",
	}

	applied, err := repo.UpdateOAuthCredentialsIfUnchanged(context.Background(), expected, next)
	require.NoError(t, err)
	require.True(t, applied)
	require.Contains(t, exec.query, "END - $9::text[]) || $2::jsonb")
	require.Contains(t, exec.query, "COALESCE($10::jsonb->>'subscription_expires_source', '') = 'entitlement_expires_at'")
	require.Contains(t, exec.query, "ARRAY['subscription_expires_at','subscription_expires_source','subscription_checked_at']")
	require.Len(t, exec.args, 15)
	payloadJSON, ok := exec.args[1].(string)
	require.True(t, ok)
	require.JSONEq(t, `{"access_token":"new-at","refresh_token":"new-rt"}`, payloadJSON)
	require.Equal(t, pq.Array([]string{}), exec.args[8])
	subscriptionJSON, ok := exec.args[9].(string)
	require.True(t, ok)
	require.JSONEq(t, `{"plan_type":"team"}`, subscriptionJSON)
	wantDeletedSubKeys := make([]string, 0)
	for _, key := range service.OpenAISubscriptionCredentialKeys() {
		if key != "plan_type" {
			wantDeletedSubKeys = append(wantDeletedSubKeys, key)
		}
	}
	sort.Strings(wantDeletedSubKeys)
	require.Equal(t, pq.Array(wantDeletedSubKeys), exec.args[10])
	require.Equal(t, false, exec.args[14])

	// Subject change forces subjectChanged=$15=true and full subscription key replacement.
	subjectExpected := &service.Account{
		ID:       43,
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Credentials: map[string]any{
			"access_token":       "old-at",
			"refresh_token":      "old-rt",
			"chatgpt_account_id": "ws-old",
			"workspace_role":     "account-owner",
		},
	}
	subjectNext := map[string]any{
		"access_token":       "new-at",
		"refresh_token":      "new-rt",
		"chatgpt_account_id": "ws-new",
	}
	applied, err = repo.UpdateOAuthCredentialsIfUnchanged(context.Background(), subjectExpected, subjectNext)
	require.NoError(t, err)
	require.True(t, applied)
	require.Len(t, exec.args, 15)
	require.Equal(t, true, exec.args[14])
	allSubKeys := service.OpenAISubscriptionCredentialKeys()
	sort.Strings(allSubKeys)
	require.Equal(t, pq.Array(allSubKeys), exec.args[10])
}
