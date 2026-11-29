//go:build integration

package repository

import (
	"fmt"
	"testing"

	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestRemoveDirectPlatformStorageMigration(t *testing.T) {
	migration, err := migrations.FS.ReadFile("261_remove_direct_platform_storage.sql")
	require.NoError(t, err)
	for _, populated := range []string{"", "batch_image_events", "batch_image_items", "batch_image_jobs", "gemini_cached_contents", "frozen_balance", "monitor"} {
		t.Run("populated="+populated, func(t *testing.T) {
			tx := testTx(t)
			_, err := tx.Exec(`
CREATE TEMP TABLE users(id bigint, frozen_balance numeric NOT NULL DEFAULT 0) ON COMMIT DROP;
CREATE TEMP TABLE groups(id bigint, allow_batch_image_generation boolean, batch_image_discount_multiplier numeric, batch_image_hold_multiplier numeric) ON COMMIT DROP;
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
			require.Equal(t, 2, fields)
			var retiredTables int
			require.NoError(t, tx.QueryRow(`SELECT count(*) FROM pg_class WHERE relnamespace=pg_my_temp_schema() AND relname IN ('batch_image_jobs','batch_image_items','batch_image_events','gemini_cached_contents')`).Scan(&retiredTables))
			require.Zero(t, retiredTables)
			_, err = tx.Exec(string(migration))
			require.NoError(t, err, "empty storage migration is repeatable")
		})
	}
}
