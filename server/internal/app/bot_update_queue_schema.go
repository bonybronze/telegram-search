package app

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// ensureBotUpdateQueueSchema adds the covering lookup indexes used by
// claimBotUpdate. It is idempotent so an interrupted online DDL can be
// retried by the normal database upgrade flow.
func ensureBotUpdateQueueSchema(ctx context.Context, conn *sql.Conn) error {
	indexes := []struct {
		name    string
		columns string
	}{
		{"idx_bot_update_pending_order", "bot_id,state,not_before,update_id,id"},
		// Queue SLO probes need the oldest enqueue time, including delayed
		// retries. This makes the lookup a single covering-index row, not a
		// count or aggregate over the pending backlog.
		{"idx_bot_update_pending_age", "bot_id,state,created_at,id"},
		{"idx_bot_update_lease_order", "bot_id,state,lease_until,update_id,id"},
		{"idx_bot_update_chat_order", "bot_id,chat_id,state,update_id,id"},
		// The priority lane orders by queue id descending. Keep that access
		// path indexable so it does not sort the entire pending backlog.
		{"idx_bot_update_pending_latest", "bot_id,state,not_before,id,update_id"},
		{"idx_bot_update_lease_latest", "bot_id,state,lease_until,id,update_id"},
	}
	changes := make([]string, 0, len(indexes))
	for _, index := range indexes {
		var exists int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics
			WHERE table_schema=DATABASE() AND table_name='ts_bot_update_queue' AND index_name=?`, index.name).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			changes = append(changes, "ADD INDEX "+index.name+"("+index.columns+")")
		}
	}
	if len(changes) == 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, "ALTER TABLE ts_bot_update_queue "+strings.Join(changes, ",")); err != nil {
		return fmt.Errorf("bot update queue indexes: %w", err)
	}
	return nil
}
