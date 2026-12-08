// Package outbox 封装 Gateway 设备事件 Outbox 表选择、启动结构校验与 Redis Stream 发布运行器。
package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	goredis "github.com/redis/go-redis/v9"

	"wattharbor/internal/platform/diagnostics"
	platformoutbox "wattharbor/internal/platform/outbox"
)

// Table 区分三库独立部署与单库部署使用的设备 Outbox 表。
type Table uint8

const (
	// TableDedicated 对应三库部署下 gateway_db.event_outbox。
	TableDedicated Table = iota
	// TableUnified 对应单库部署下 wattharbor.gateway_event_outbox。
	TableUnified
)

// Name 返回受控白名单 Outbox 表名。
func (t Table) Name() string {
	return t.queue().Table()
}

func (t Table) queue() platformoutbox.Queue {
	if t == TableUnified {
		return platformoutbox.QueueGatewayUnified
	}
	return platformoutbox.QueueGateway
}

// Validate 在开放设备接入前核对实际数据库 Outbox 表布局与 APP_UNIFIED_DATABASE 一致。
func (t Table) Validate(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("MySQL 连接池未初始化")
	}
	var separate int64
	err := db.QueryRowContext(
		ctx,
		`SELECT CAST(EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema = DATABASE()
		 AND table_name = 'gateway_event_outbox') AS SIGNED)`,
	).Scan(&separate)
	if err != nil {
		return fmt.Errorf("检查设备 Outbox 布局失败: %w", err)
	}
	if (separate != 0) != (t == TableUnified) {
		return errors.New("APP_UNIFIED_DATABASE 与设备 Outbox 布局不符")
	}
	table := t.Name()
	rows, err := db.QueryContext(
		ctx,
		fmt.Sprintf("SELECT o.event_id, e.event_key FROM %s o JOIN device_event e ON e.event_key = o.event_id LIMIT 0", table),
	)
	if err != nil {
		return fmt.Errorf("核对设备 Outbox 表失败: %w", err)
	}
	return rows.Close()
}

// Run 启动基于平台 Outbox 发布的循环，将设备事件可靠投递至 device_event_stream。
func Run(ctx context.Context, db *sql.DB, table Table, rdb *goredis.Client, scanners *diagnostics.Scanners) error {
	return platformoutbox.Run(ctx, db, table.queue(), rdb, scanners)
}
