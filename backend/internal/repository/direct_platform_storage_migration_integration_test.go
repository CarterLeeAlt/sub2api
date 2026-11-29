//go:build integration

package repository

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestRemoveDirectPlatformStorageMigration(t *testing.T) {
	migration, err := migrations.FS.ReadFile("261_remove_direct_platform_storage.sql")
	require.NoError(t, err)
	for _, populated := range []string{"", "batch_image_events", "batch_image_items", "batch_image_jobs", "gemini_cached_contents", "frozen_balance", "monitor"} {
		t.Run("populated="+populated, func(t *testing.T) {
			tx := directPlatformMigrationTx(t)
			var err error
			switch populated {
			case "":
			case "frozen_balance":
				_, err = tx.Exec("UPDATE users SET frozen_balance=1")
			case "monitor":
				_, err = tx.Exec("INSERT INTO channel_monitors VALUES ('gemini')")
			default:
				_, err = tx.Exec(fmt.Sprintf("INSERT INTO %s VALUES (1)", populated))
			}
			require.NoError(t, err)
			_, err = tx.Exec("SAVEPOINT before_removal")
			require.NoError(t, err)
			_, err = tx.Exec(string(migration))
			if populated != "" {
				require.Error(t, err)
				_, err = tx.Exec("ROLLBACK TO SAVEPOINT before_removal")
				require.NoError(t, err)
				var count int
				require.NoError(t, tx.QueryRow("SELECT count(*) FROM users").Scan(&count))
				require.Equal(t, 1, count, "failed migration preserves data")
				return
			}
			require.NoError(t, err)
			var fields int
			require.NoError(t, tx.QueryRow(`SELECT count(*) FROM pg_attribute WHERE attrelid IN ('pg_temp.users'::regclass,'pg_temp.groups'::regclass) AND attnum>0 AND NOT attisdropped`).Scan(&fields))
			require.Equal(t, 4, fields)
			var retiredTables int
			require.NoError(t, tx.QueryRow(`SELECT count(*) FROM pg_class WHERE relnamespace=pg_my_temp_schema() AND relname IN ('batch_image_jobs','batch_image_items','batch_image_events','gemini_cached_contents')`).Scan(&retiredTables))
			require.Zero(t, retiredTables)
			_, err = tx.Exec(string(migration))
			require.NoError(t, err, "empty storage migration is repeatable")
		})
	}
}

func directPlatformMigrationTx(t *testing.T) *sql.Tx {
	t.Helper()
	tx := testTx(t)
	_, err := tx.Exec(`
CREATE TEMP TABLE users(id bigint, frozen_balance numeric NOT NULL DEFAULT 0) ON COMMIT DROP;
CREATE TEMP TABLE groups(id bigint, platform text DEFAULT 'anthropic', deleted_at timestamptz, allow_batch_image_generation boolean, batch_image_discount_multiplier numeric, batch_image_hold_multiplier numeric) ON COMMIT DROP;
CREATE TEMP TABLE accounts(id bigint, platform text, deleted_at timestamptz) ON COMMIT DROP;
CREATE TEMP TABLE composite_model_routes(id bigint, group_id bigint, target_platform text, enabled boolean DEFAULT true, deleted_at timestamptz) ON COMMIT DROP;
CREATE TEMP TABLE usage_logs(id bigint, platform text, account_id bigint, group_id bigint) ON COMMIT DROP;
CREATE TEMP TABLE channel_monitors(provider text) ON COMMIT DROP;
CREATE TEMP TABLE channel_monitor_request_templates(provider text) ON COMMIT DROP;
CREATE TEMP TABLE batch_image_jobs(id bigint) ON COMMIT DROP;
CREATE TEMP TABLE batch_image_items(id bigint) ON COMMIT DROP;
CREATE TEMP TABLE batch_image_events(id bigint) ON COMMIT DROP;
CREATE TEMP TABLE gemini_cached_contents(id bigint) ON COMMIT DROP;
INSERT INTO users VALUES (1,0);
INSERT INTO groups(id) VALUES (1);
INSERT INTO channel_monitors VALUES ('antigravity');
INSERT INTO channel_monitor_request_templates VALUES ('deepseek');`)
	require.NoError(t, err)
	return tx
}

func TestRemoveDirectPlatformStorageMigrationPlatformBoundary(t *testing.T) {
	migration, err := migrations.FS.ReadFile("261_remove_direct_platform_storage.sql")
	require.NoError(t, err)
	for _, platform := range []string{"gemini", "typesafe", "kimi", "minimax", "opencode_go", "command_code", "cline", "unknown"} {
		for _, entity := range []string{"account", "group", "route"} {
			t.Run(platform+"/"+entity, func(t *testing.T) {
				tx := directPlatformMigrationTx(t)
				var err error
				switch entity {
				case "account":
					_, err = tx.Exec("INSERT INTO accounts(id,platform) VALUES(42,$1)", platform)
				case "group":
					_, err = tx.Exec("INSERT INTO groups(id,platform) VALUES(42,$1)", platform)
				case "route":
					_, err = tx.Exec("INSERT INTO composite_model_routes(id,group_id,target_platform) VALUES(42,1,$1)", platform)
				}
				require.NoError(t, err)
				_, err = tx.Exec("SAVEPOINT boundary")
				require.NoError(t, err)
				_, err = tx.Exec(string(migration))
				require.ErrorContains(t, err, entity)
				require.ErrorContains(t, err, "42")
				_, err = tx.Exec("ROLLBACK TO SAVEPOINT boundary")
				require.NoError(t, err)
				var table string
				require.NoError(t, tx.QueryRow("SELECT to_regclass('batch_image_jobs')::text").Scan(&table))
				require.NotEmpty(t, table, "rejected upgrade keeps storage intact")
			})
		}
	}
	t.Run("registered platforms and historical records survive", func(t *testing.T) {
		tx := directPlatformMigrationTx(t)
		for i, platform := range domain.ConcretePlatformIDs() {
			id := int64(i + 10)
			_, err := tx.Exec("INSERT INTO accounts(id,platform) VALUES($1,$2)", id, platform)
			require.NoError(t, err)
			_, err = tx.Exec("INSERT INTO groups(id,platform) VALUES($1,$2)", id, platform)
			require.NoError(t, err)
			_, err = tx.Exec("INSERT INTO composite_model_routes(id,group_id,target_platform) VALUES($1,1,$2)", id, platform)
			require.NoError(t, err)
		}
		_, err := tx.Exec(`INSERT INTO groups(id,platform) VALUES(30,'composite');
INSERT INTO accounts VALUES(40,'gemini',NOW());
INSERT INTO groups(id,platform,deleted_at) VALUES(40,'gemini',NOW());
INSERT INTO composite_model_routes VALUES(40,1,'gemini',true,NOW()),(41,1,'gemini',false,NULL),(42,40,'gemini',true,NULL);
INSERT INTO usage_logs VALUES(40,'gemini',40,40);`)
		require.NoError(t, err)
		_, err = tx.Exec(string(migration))
		require.NoError(t, err)
		var count int
		require.NoError(t, tx.QueryRow("SELECT count(*) FROM usage_logs WHERE platform='gemini'").Scan(&count))
		require.Equal(t, 1, count)
		require.NoError(t, tx.QueryRow("SELECT count(*) FROM accounts WHERE id=40 AND deleted_at IS NOT NULL").Scan(&count))
		require.Equal(t, 1, count)
	})
}
