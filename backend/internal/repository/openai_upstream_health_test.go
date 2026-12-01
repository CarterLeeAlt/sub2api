//go:build unit

package repository

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/migrate"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAIUpstreamHealthPostgresCAS(t *testing.T) {
	dsn := os.Getenv("SCOPED_ADMIN_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated SCOPED_ADMIN_TEST_DSN")
	}
	base, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	name := fmt.Sprintf("openai_health_%d", time.Now().UnixNano())
	_, err = base.Exec(`CREATE SCHEMA ` + name)
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn+" search_path="+name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(); _, _ = base.Exec(`DROP SCHEMA ` + name + ` CASCADE`); _ = base.Close() })
	driver := entsql.OpenDB(dialect.Postgres, db)
	client := dbent.NewClient(dbent.Driver(driver))
	ctx := context.Background()
	require.NoError(t, migrate.Create(ctx, migrate.NewSchema(driver), []*schema.Table{migrate.ProxiesTable, migrate.AccountsTable, migrate.GroupsTable, migrate.AccountGroupsTable}, migrate.WithForeignKeys(false)))
	_, err = db.Exec(`CREATE TABLE scheduler_outbox(id BIGSERIAL PRIMARY KEY,event_type TEXT,account_id BIGINT,group_id BIGINT,payload JSONB,dedup_key TEXT,created_at TIMESTAMPTZ DEFAULT NOW());CREATE UNIQUE INDEX health_outbox_dedup ON scheduler_outbox(dedup_key) WHERE dedup_key IS NOT NULL`)
	require.NoError(t, err)
	repo := newAccountRepositoryWithSQL(client, db, nil)
	a := &service.Account{Name: "health", Platform: "openai", Type: "oauth", Status: "active", Schedulable: false, Credentials: map[string]any{"access_token": "old", "refresh_token": "refresh"}}
	require.NoError(t, repo.Create(ctx, a))
	read := func() *service.Account { got, err := repo.GetByID(ctx, a.ID); require.NoError(t, err); return got }
	stale := read()
	state := service.OpenAIUpstreamHealth{Kind: "auth_invalid", Source: "quota", Message: "revoked", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	applied, err := repo.SaveOpenAIUpstreamHealth(ctx, stale, state)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, "error", read().Status)
	require.False(t, read().Schedulable)
	require.NoError(t, repo.Update(ctx, stale))
	require.Equal(t, "error", read().Status)
	require.Contains(t, read().Extra, service.OpenAIUpstreamHealthExtraKey)
	parentID := a.ID
	shadow := &service.Account{Name: "shadow", Platform: "openai", Type: "oauth", Status: "active", Schedulable: true, ParentAccountID: &parentID, Credentials: map[string]any{}}
	require.NoError(t, repo.Create(ctx, shadow))
	shadowView, err := repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.Contains(t, shadowView.Extra, service.OpenAIUpstreamHealthExtraKey)
	require.Equal(t, "active", shadowView.Status, "credential failure belongs to parent, not shadow")
	// Ordinary extra writes cannot forge or erase authentication observations.
	require.NoError(t, repo.UpdateExtra(ctx, a.ID, map[string]any{service.OpenAIUpstreamHealthExtraKey: nil}))
	require.Contains(t, read().Extra, service.OpenAIUpstreamHealthExtraKey)
	// A different operation's success cannot clear a credential failure.
	success := state
	success.Kind = "ok"
	success.ObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	applied, err = repo.SaveOpenAIUpstreamHealth(ctx, read(), success)
	require.NoError(t, err)
	require.False(t, applied)
	// A newly authorized credential is protected from in-flight failures using the old token.
	require.NoError(t, repo.UpdateCredentials(ctx, a.ID, map[string]any{"access_token": "new", "refresh_token": "new-refresh"}))
	applied, err = repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, a.ID, stale.Credentials, stale.ProxyID, map[string]any{"access_token": "late", "refresh_token": "late"})
	require.NoError(t, err)
	require.False(t, applied)
	require.Equal(t, "new-refresh", read().GetOpenAIRefreshToken())
	require.NotContains(t, read().Extra, service.OpenAIUpstreamHealthExtraKey)
	require.NoError(t, repo.ClearError(ctx, a.ID))
	state.ObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	applied, err = repo.SaveOpenAIUpstreamHealth(ctx, stale, state)
	require.NoError(t, err)
	require.False(t, applied)
	require.Equal(t, "active", read().Status)
	state.Kind = "auth_refresh_required"
	applied, err = repo.SaveOpenAIUpstreamHealth(ctx, read(), state)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, "active", read().Status)
	require.NotNil(t, read().TempUnschedulableUntil)
	require.False(t, read().Schedulable)
	// Non-auth failures do not overwrite an outstanding authentication problem.
	state.Kind = "network_error"
	state.ObservedAt = time.Now().UTC().Format(time.RFC3339Nano)
	applied, err = repo.SaveOpenAIUpstreamHealth(ctx, read(), state)
	require.NoError(t, err)
	require.False(t, applied)
	require.NoError(t, repo.UpdateCredentials(ctx, a.ID, map[string]any{"access_token": "refreshed", "refresh_token": "new-refresh"}))
	require.Nil(t, read().TempUnschedulableUntil)
	require.NotContains(t, read().Extra, service.OpenAIUpstreamHealthExtraKey)
	shadowView, err = repo.GetByID(ctx, shadow.ID)
	require.NoError(t, err)
	require.NotContains(t, shadowView.Extra, service.OpenAIUpstreamHealthExtraKey)
	// 非认证类瞬时故障（如 account_test 429）可被任意更晚来源的成功交互自动清除，
	// 但早于故障时间的 ok 不会误清，且本来无故障时 ok 不产生无意义写盘。
	noOpOK, err := repo.SaveOpenAIUpstreamHealth(ctx, read(), service.OpenAIUpstreamHealth{
		Kind: "ok", Source: "quota", ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.False(t, noOpOK)

	failAt := time.Now().UTC()
	applied, err = repo.SaveOpenAIUpstreamHealth(ctx, read(), service.OpenAIUpstreamHealth{
		Kind: "rate_limited", Source: "account_test", Message: "The usage limit has been reached", ObservedAt: failAt.Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.True(t, applied)
	require.Contains(t, read().Extra, service.OpenAIUpstreamHealthExtraKey)

	// 更早时刻的 ok 不得清除较晚的故障。
	applied, err = repo.SaveOpenAIUpstreamHealth(ctx, read(), service.OpenAIUpstreamHealth{
		Kind: "ok", Source: "quota", ObservedAt: failAt.Add(-time.Second).Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.False(t, applied)
	require.Contains(t, read().Extra, service.OpenAIUpstreamHealthExtraKey)

	// 较晚时刻的另一来源（quota）成功即可清除非认证瞬时故障。
	applied, err = repo.SaveOpenAIUpstreamHealth(ctx, read(), service.OpenAIUpstreamHealth{
		Kind: "ok", Source: "quota", ObservedAt: failAt.Add(time.Second).Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.True(t, applied)
	require.NotContains(t, read().Extra, service.OpenAIUpstreamHealthExtraKey)
	// Token expiry blocks selection immediately; it must not turn a temporary
	// credential deadline into a permanent manual scheduling switch.
	deadline := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	for _, tc := range []struct {
		name, source string
		wantSwitch   bool
	}{{"token expiry", "0", true}, {"business expiry", fmt.Sprint(deadline.Unix()), false}, {"legacy expiry", "", false}} {
		extra := map[string]any{}
		if tc.source != "" {
			extra[service.CodexImportBusinessExpiryKey] = tc.source
		}
		acct := &service.Account{Name: tc.name, Platform: "openai", Type: "oauth", Status: "active", Schedulable: true, AutoPauseOnExpired: true, ExpiresAt: &deadline, Extra: extra, Credentials: map[string]any{"access_token": "fixture"}}
		require.NoError(t, repo.Create(ctx, acct))
		_, err := repo.AutoPauseExpiredAccounts(ctx, time.Now())
		require.NoError(t, err)
		saved, err := repo.GetByID(ctx, acct.ID)
		require.NoError(t, err)
		require.False(t, saved.IsSchedulable())
		require.Equal(t, tc.wantSwitch, saved.Schedulable)
	}
}
