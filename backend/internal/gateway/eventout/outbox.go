// Package eventout 封装 Gateway 设备事件 Outbox 表选择、启动结构校验与 Redis Stream 发布运行器。
package eventout

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	goredis "github.com/redis/go-redis/v9"

	"wattharbor/internal/platform/diagnostics"
	platformoutbox "wattharbor/internal/platform/outbox"
)

// Table 标识 Gateway 使用的受控设备事件 Outbox 表。
type Table uint8

const (
	// TableGateway 对应 wattharbor.gateway_event_outbox。
	TableGateway Table = iota
)

// Name 返回受控白名单 Outbox 表名。
func (t Table) Name() string {
	return t.queue().Table()
}

func (t Table) queue() platformoutbox.Queue {
	return platformoutbox.QueueGateway
}

// Validate 在开放设备接入前核对实际数据库 gateway_event_outbox 表与 device_event 存在且可联查。
func (t Table) Validate(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("MySQL 连接池未初始化")
	}
	table := t.Name()
	rows, err := db.QueryContext(
		ctx,
		fmt.Sprintf("SELECT o.event_id, e.event_key FROM %s o JOIN device_event e ON e.event_key = o.event_id LIMIT 0", table),
	)
	if err != nil {
		return fmt.Errorf("核对设备 Outbox 表失败: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
	}
	return rows.Err()
}

// Run 启动基于平台 Outbox 发布的循环，将设备事件可靠投递至 device_event_stream。
func Run(ctx context.Context, db *sql.DB, table Table, rdb *goredis.Client, scanners *diagnostics.Scanners) error {
	return platformoutbox.Run(ctx, db, table.queue(), rdb, scanners)
}
