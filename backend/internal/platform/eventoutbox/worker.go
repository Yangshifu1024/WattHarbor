package eventoutbox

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
	outboxBatchSize   = 100
	outboxSendTimeout = 3 * time.Second
)

// Queue 表示 Central/Worker 受支持的固定 Outbox 队列表与事件来源枚举。
type Queue string

const (
	// QueueUser 表示 C 端及核心充电领域事件表（event_outbox）。
	QueueUser Queue = "user"
	// QueueAdmin 表示后台运营/审计类事件表（admin_event_outbox）。
	QueueAdmin Queue = "admin"
)

// Table 返回队列对应的受控数据库表名。
func (q Queue) Table() string {
	switch q {
	case QueueAdmin:
		return "admin_event_outbox"
	default:
		return "event_outbox"
	}
}

// Source 返回写入 Redis Stream 时的事件来源标识。
func (q Queue) Source() string {
	if q == QueueAdmin {
		return "admin"
	}
	return "user"
}

// Scanner 返回登记在诊断快照中的扫描器名称。
func (q Queue) Scanner() string {
	if q == QueueAdmin {
		return "outbox admin"
	}
	return "outbox user"
}

// Validate 校验目标 Outbox 表已随迁移创建，避免启动期无谓写库。
func (q Queue) Validate(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("Outbox 校验缺少数据库连接池")
	}
	query := fmt.Sprintf("SELECT event_id, stream, envelope_json, status, scheduled_at FROM %s LIMIT 0", q.Table())
	if _, err := db.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("核对 %s Outbox 表失败: %w", q.Table(), err)
	}
	return nil
}

// Run 每秒扫描到期未发布事件并投递到 Redis Stream；收到 ctx 取消后停止领取并结束循环。
func Run(ctx context.Context, db *sql.DB, q Queue, stream *goredis.Client, scanners *diagnostics.Scanners) {
	if db == nil || stream == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runScan := func() error {
				return PublishBatch(ctx, db, q, stream)
			}
			var err error
			if scanners != nil {
				err = scanners.Run(q.Scanner(), runScan)
			} else {
				err = runScan()
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("Outbox 发布事务失败", "source", q.Source(), "error", err)
			}
		}
	}
}

type outboxRow struct {
	id         uint64
	eventID    string
	streamName string
	payload    string
	retries    uint32
}

// PublishBatch 在 READ COMMITTED 事务中通过 FOR UPDATE SKIP LOCKED 领取一批待发布事件。
// 行锁持续到 Redis XADD 与 MySQL 状态提交完成，Redis 收到但提交失败时沿用原 event_id 重试幂等。
func PublishBatch(ctx context.Context, db *sql.DB, q Queue, stream *goredis.Client) error {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return fmt.Errorf("启动 Outbox 发布事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	table := q.Table()
	selectSQL := fmt.Sprintf(
		`SELECT id, event_id, stream, CAST(envelope_json AS CHAR), retry_count
		 FROM %s
		 WHERE status IN ('pending', 'failed') AND scheduled_at <= UTC_TIMESTAMP(3)
		 ORDER BY id LIMIT ? FOR UPDATE SKIP LOCKED`,
		table,
	)
	rows, err := tx.QueryContext(ctx, selectSQL, outboxBatchSize)
	if err != nil {
		return fmt.Errorf("领取待发布事件失败: %w", err)
	}
	var pending []outboxRow
	for rows.Next() {
		var r outboxRow
		if scanErr := rows.Scan(&r.id, &r.eventID, &r.streamName, &r.payload, &r.retries); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	pubSQL := fmt.Sprintf("UPDATE %s SET status = 'published', published_at = UTC_TIMESTAMP(3), last_error = NULL WHERE id = ?", table)
	failSQL := fmt.Sprintf("UPDATE %s SET status = 'failed', retry_count = retry_count + 1, last_error = ?, scheduled_at = TIMESTAMPADD(SECOND, ?, UTC_TIMESTAMP(3)) WHERE id = ?", table)

	for _, item := range pending {
		if ctx.Err() != nil {
			break
		}
		sendCtx, cancel := context.WithTimeout(ctx, outboxSendTimeout)
		_, xaddErr := stream.XAdd(sendCtx, &goredis.XAddArgs{
			Stream: item.streamName,
			ID:     "*",
			Values: map[string]any{
				"event_id": item.eventID,
				"source":   q.Source(),
				"payload":  item.payload,
			},
		}).Result()
		cancel()

		if xaddErr == nil {
			if _, err := tx.ExecContext(ctx, pubSQL, item.id); err != nil {
				return fmt.Errorf("标记 Outbox 已发布失败: %w", err)
			}
			continue
		}

		lastErr := "Redis 拒绝写入 Stream"
		var netErr net.Error
		if errors.Is(xaddErr, context.DeadlineExceeded) || errors.As(xaddErr, &netErr) {
			lastErr = "Redis Stream 写入超时或连接中断"
		}
		backoff := uint32(1) << min(item.retries, 8)
		if _, err := tx.ExecContext(ctx, failSQL, lastErr, backoff, item.id); err != nil {
			return fmt.Errorf("记录 Outbox 发布退避失败: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交 Outbox 发布事务失败: %w", err)
	}
	return nil
}
