package app

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Preserve the established post classification, including its collation and
// legacy URL edge cases. STORED moves this work to writes rather than searches.
func catalogPostGeneratedExpression() string {
	return `url REGEXP '^https://t[.]me/[A-Za-z0-9_]{4,32}/[1-9][0-9]*$'`
}

// DDL is guarded by the application migration lock. Check metadata rather than
// relying on CREATE INDEX IF NOT EXISTS, which is not available in MySQL 8.
func ensureCatalogScaleSchema(ctx context.Context, conn *sql.Conn) error {
	var exists int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema=DATABASE() AND table_name='ts_resources' AND column_name='is_post'`).Scan(&exists); err != nil {
		return err
	}
	changes := []string{}
	if exists == 0 {
		changes = append(changes, "ADD COLUMN is_post TINYINT UNSIGNED GENERATED ALWAYS AS ("+catalogPostGeneratedExpression()+") STORED")
	}
	indexes := []struct {
		name    string
		columns string
	}{
		{"idx_resource_status_id", "status,id"},
		{"idx_resource_status_scope", "status,is_post,id"},
		{"idx_resource_status_created", "status,created_at,id"},
		{"idx_resource_status_featured", "status,featured,id"},
		{"idx_resource_featured_id", "featured,id"},
		{"idx_resource_owner_scope", "owner_id,is_post,id,type"},
	}
	for _, index := range indexes {
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics
			WHERE table_schema=DATABASE() AND table_name='ts_resources' AND index_name=?`, index.name).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			changes = append(changes, "ADD INDEX "+index.name+"("+index.columns+")")
		}
	}
	if len(changes) == 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, "ALTER TABLE ts_resources "+strings.Join(changes, ",")); err != nil {
		return fmt.Errorf("catalog search indexes: %w", err)
	}
	return nil
}
