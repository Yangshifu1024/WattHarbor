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
	"go.laravel.com/db"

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
	// QueueGateway 对应 wattharbor.gateway_event_outbox。
	QueueGateway Queue = iota
	// QueueUser 对应 C 端与充电业务使用的 event_outbox。
	QueueUser
	// QueueAdmin 对应管理后台使用的 admin_event_outbox。
	QueueAdmin
)

// Table 返回队列对应的受控数据库表名。
func (q Queue) Table() string {
	switch q {
	case QueueGateway:
		return "gateway_event_outbox"
	case QueueAdmin:
		return "admin_event_outbox"
	case QueueUser:
		return "event_outbox"
	default:
		return "event_outbox"
	}
}

func (q Queue) source() string {
	switch q {
	case QueueGateway:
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
	case QueueGateway:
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
func (q Queue) Validate(ctx context.Context, sqlDB *sql.DB) error {
	dbCtx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return errors.New("MySQL 连接池未初始化")
	}
	table := q.Table()
	if _, err := db.Table(table).
		Select("event_id", "stream", "envelope_json", "status", "scheduled_at").
		Limit(0).
		Get[struct{ EventID string }](dbCtx); err != nil {
		return fmt.Errorf("核对 %s Outbox 表失败: %w", table, err)
	}
	return nil
}

// Run 每秒领取一次到期记录并发布到 Redis Stream，收到 ctx 取消后停止下轮扫描并完成当前事务。
func Run(ctx context.Context, sqlDB *sql.DB, queue Queue, stream *goredis.Client, scanners *diagnostics.Scanners) error {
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
					return PublishBatch(ctx, sqlDB, queue, stream)
				})
			} else {
				err = PublishBatch(ctx, sqlDB, queue, stream)
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("Outbox 发布事务失败", "source", queue.source(), "error", err)
			}
		}
	}
}

type pendingEntity struct {
	ID         uint64 `db:"id"`
	EventID    string `db:"event_id"`
	Stream     string `db:"stream"`
	Payload    string `db:"payload"`
	RetryCount uint32 `db:"retry_count"`
}

// PublishBatch 在 READ COMMITTED 隔离级别下领取最多 100 条未锁定到期事件，
// 持锁直到 Redis XADD 应答并提交发布标记或退避更新。
// 若 Redis 已收到而 MySQL 提交失败，下次重试将沿用同一 event_id 供下游幂等去重。
func PublishBatch(ctx context.Context, sqlDB *sql.DB, queue Queue, stream *goredis.Client) error {
	if stream == nil {
		return errors.New("Outbox 发布依赖未初始化")
	}
	if !mysql.HasDB(ctx) && sqlDB == nil {
		return errors.New("Outbox 发布依赖未初始化")
	}

	var txCtx context.Context
	if mysql.HasDB(ctx) {
		txCtx = mysql.ReadCommitted(ctx)
	} else {
		var err error
		if txCtx, err = mysql.EnsureContext(ctx, sqlDB); err != nil {
			return fmt.Errorf("初始化 Outbox 数据库句柄失败: %w", err)
		}
	}

	table := queue.Table()
	err := db.Transaction(txCtx, func(tx context.Context) error {
		batch, err := db.Table(table).
			Select("id", "event_id", "stream").
			SelectRaw("CAST(envelope_json AS CHAR) AS payload").
			Select("retry_count").
			WhereIn("status", []string{"pending", "failed"}).
			WhereRaw("scheduled_at <= UTC_TIMESTAMP(3)").
			OrderBy("id").
			Limit(batchSize).
			LockForUpdate().
			SkipLocked().
			Get[pendingEntity](tx)
		if err != nil {
			return fmt.Errorf("领取待发布事件失败: %w", err)
		}

		for _, item := range batch {
			if tx.Err() != nil {
				break
			}
			pubCtx, cancel := context.WithTimeout(tx, sendTimeout)
			_, xErr := stream.XAdd(pubCtx, &goredis.XAddArgs{
				Stream: item.Stream,
				ID:     "*",
				Values: map[string]any{
					"event_id": item.EventID,
					"source":   queue.source(),
					"payload":  item.Payload,
				},
			}).Result()
			cancel()

			if xErr == nil {
				if _, err := db.Table(table).WhereEq("id", item.ID).Update(tx, db.Values{
					"status":       "published",
					"published_at": db.Raw("UTC_TIMESTAMP(3)"),
					"last_error":   nil,
				}); err != nil {
					return fmt.Errorf("标记 Outbox 已发布失败: %w", err)
				}
				continue
			}

			lastError := classifyRedisError(xErr)
			backoffSec := uint32(1) << min(item.RetryCount, 8)
			if _, err := db.Table(table).WhereEq("id", item.ID).Update(tx, db.Values{
				"status":       "failed",
				"retry_count":  db.Raw("retry_count + 1"),
				"last_error":   lastError,
				"scheduled_at": db.Raw("TIMESTAMPADD(SECOND, ?, UTC_TIMESTAMP(3))", backoffSec),
			}); err != nil {
				return fmt.Errorf("记录 Outbox 发布退避失败: %w", err)
			}
		}
		return nil //nolint:nilerr // 上下文取消后仍需提交本批已投递事件的状态更新
	})
	if err != nil {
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
