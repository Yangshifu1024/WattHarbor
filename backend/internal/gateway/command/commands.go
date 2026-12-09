// Package command 实现充电启动占用、用户主动停机与超时补偿命令的数据库持久化和设备下行编排。
package command

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"wattharbor/internal/gateway/session"
	"wattharbor/internal/platform/diagnostics"
)

var (
	// ErrConflict 表示授权参数、订单归属、端口状态或命令身份发生冲突。
	ErrConflict = errors.New("命令授权或端口占用冲突")
)

func isDuplicateKey(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}

// RetryStops 每五秒依次扫描启动补偿与用户停机待重试队列并向在线设备补发；上下文取消时立即停止。
func RetryStops(ctx context.Context, db *sql.DB, registry *session.Registry, scanners *diagnostics.Scanners) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return
		}
		if err := scanners.Run("compensation stop retry", func() error {
			return retryCompensationBatch(ctx, db, registry)
		}); err != nil {
			slog.Warn("补偿任务查询失败", "error", err)
		}
		if ctx.Err() == nil {
			if err := scanners.Run("user stop retry", func() error {
				return retryStopBatch(ctx, db, registry)
			}); err != nil {
				slog.Warn("用户停机重试查询失败", "error", err)
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
