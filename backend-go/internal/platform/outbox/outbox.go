// Package outbox 实现基于 MySQL FOR UPDATE SKIP LOCKED 与 Redis Stream XADD 的可靠事件发布。
package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/mysql"
)

const (
	batchSize   = 100
	sendTimeout = 3 * time.Second
)

// Queue 枚举允许访问的固定 Outbox 表与来源标识，避免调用方传入任意表名。
type Queue uint8

const (
	// QueueGateway 对应三库部署下 gateway_db.event_outbox。
	QueueGateway Queue = iota
	// QueueGatewayUnified 对应单库部署下 wattharbor.gateway_event_outbox。
	QueueGatewayUnified
	// QueueUser 对应 C 端与充电业务使用的 event_outbox。
	QueueUser
	// QueueAdmin 对应管理后台使用的 admin_event_outbox。
	QueueAdmin
)

// Table 返回队列对应的受控数据库表名。
func (q Queue) Table() string {
	switch q {
	case QueueGatewayUnified:
		return "gateway_event_outbox"
	case QueueAdmin:
		return "admin_event_outbox"
	case QueueGateway, QueueUser:
		return "event_outbox"
	default:
		return "event_outbox"
	}
}

func (q Queue) source() string {
	switch q {
	case QueueGateway, QueueGatewayUnified:
		return "gateway"
	case QueueUser:
		return "user"
	case QueueAdmin:
		return "admin"
	default:
		return "user"
	}
}

func (q Queue) scannerName() string {
	switch q {
	case QueueGateway, QueueGatewayUnified:
		return "outbox gateway"
	case QueueUser:
		return "outbox user"
	case QueueAdmin:
		return "outbox admin"
	default:
		return "outbox user"
	}
}

// Validate 在进程启动时核对目标 Outbox 表及必需列是否存在，不触发领取或写入。
func (q Queue) Validate(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("MySQL 连接池未初始化")
	}
	table := q.Table()
	query := fmt.Sprintf("SELECT event_id, stream, envelope_json, status, scheduled_at FROM %s LIMIT 0", table)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("核对 %s Outbox 表失败: %w", table, err)
	}
	return rows.Close()
}

// Run 每秒领取一次到期记录并发布到 Redis Stream，收到 ctx 取消后停止下轮扫描并完成当前事务。
func Run(ctx context.Context, db *sql.DB, queue Queue, stream *goredis.Client, scanners *diagnostics.Scanners) error {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			var err error
			if scanners != nil {
				err = scanners.Run(queue.scannerName(), func() error {
					return PublishBatch(ctx, db, queue, stream)
				})
			} else {
				err = PublishBatch(ctx, db, queue, stream)
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("Outbox 发布事务失败", "source", queue.source(), "error", err)
			}
		}
	}
}

type pendingRow struct {
	id      uint64
	eventID string
	stream  string
	payload string
	retries uint32
}

// PublishBatch 在 READ COMMITTED 隔离级别下领取最多 100 条未锁定到期事件，
// 持锁直到 Redis XADD 应答并提交发布标记或退避更新。
// 若 Redis 已收到而 MySQL 提交失败，下次重试将沿用同一 event_id 供下游幂等去重。
func PublishBatch(ctx context.Context, db *sql.DB, queue Queue, stream *goredis.Client) error {
	if db == nil || stream == nil {
		return errors.New("Outbox 发布依赖未初始化")
	}
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return fmt.Errorf("启动 Outbox 发布事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	table := queue.Table()
	selectSQL := fmt.Sprintf(
		"SELECT id, event_id, stream, CAST(envelope_json AS CHAR), retry_count FROM %s "+
			"WHERE status IN ('pending', 'failed') AND scheduled_at <= UTC_TIMESTAMP(3) "+
			"ORDER BY id LIMIT ? FOR UPDATE SKIP LOCKED",
		table,
	)
	rows, err := tx.QueryContext(ctx, selectSQL, batchSize)
	if err != nil {
		return fmt.Errorf("领取待发布事件失败: %w", err)
	}
	var batch []pendingRow
	for rows.Next() {
		var row pendingRow
		if scanErr := rows.Scan(&row.id, &row.eventID, &row.stream, &row.payload, &row.retries); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("读取待发布事件失败: %w", scanErr)
		}
		batch = append(batch, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("遍历待发布事件失败: %w", err)
	}
	_ = rows.Close()

	markSQL := fmt.Sprintf("UPDATE %s SET status = 'published', published_at = UTC_TIMESTAMP(3), last_error = NULL WHERE id = ?", table)
	failSQL := fmt.Sprintf("UPDATE %s SET status = 'failed', retry_count = retry_count + 1, last_error = ?, scheduled_at = TIMESTAMPADD(SECOND, ?, UTC_TIMESTAMP(3)) WHERE id = ?", table)

	for _, item := range batch {
		if ctx.Err() != nil {
			break
		}
		pubCtx, cancel := context.WithTimeout(ctx, sendTimeout)
		_, xErr := stream.XAdd(pubCtx, &goredis.XAddArgs{
			Stream: item.stream,
			ID:     "*",
			Values: map[string]any{
				"event_id": item.eventID,
				"source":   queue.source(),
				"payload":  item.payload,
			},
		}).Result()
		cancel()

		if xErr == nil {
			if _, err := tx.ExecContext(ctx, markSQL, item.id); err != nil {
				return fmt.Errorf("标记 Outbox 已发布失败: %w", err)
			}
			continue
		}

		lastError := classifyRedisError(xErr)
		backoffSec := uint32(1) << min(item.retries, 8)
		if _, err := tx.ExecContext(ctx, failSQL, lastError, backoffSec, item.id); err != nil {
			return fmt.Errorf("记录 Outbox 发布退避失败: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交 Outbox 发布事务失败: %w", err)
	}
	return nil
}

func classifyRedisError(err error) string {
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) {
		return "Redis Stream 写入超时或连接中断"
	}
	return "Redis 拒绝写入 Stream"
}
