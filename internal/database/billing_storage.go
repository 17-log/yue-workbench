package database

import (
	"context"
	"database/sql"
)

// BillingStorageReady checks the primary and its streaming physical standbys
// using the billing connection's actual durability settings.
func BillingStorageReady(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) bool {
	var ready bool
	err := db.QueryRowContext(ctx, `
		WITH settings AS (SELECT current_setting('synchronous_standby_names') AS standbys)
		SELECT NOT pg_is_in_recovery()
			AND current_setting('fsync')='on'
			AND current_setting('synchronous_commit') IN ('on','remote_apply')
			AND btrim(standbys)<>''
			AND (SELECT count(*) FROM pg_stat_replication AS sender
				WHERE state='streaming' AND sync_state IN ('sync','quorum')
				AND flush_lsn IS NOT NULL AND replay_lsn IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM pg_replication_slots
					WHERE active_pid=sender.pid AND slot_type='logical')
			) >= GREATEST(1, COALESCE(substring(standbys FROM
				'(?i)^[[:space:]]*(?:(?:FIRST|ANY)[[:space:]]+)?([0-9]+)[[:space:]]*[(]')::int, 1))
		FROM settings`).Scan(&ready)
	return err == nil && ready
}
