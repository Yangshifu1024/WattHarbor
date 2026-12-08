// Package ops 提供 Gateway 后台扫描器执行监控、命令积压诊断及周期性历史清理调度。
package ops

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"wattharbor/internal/platform/diagnostics"
)

// Diagnostics 在 1 秒共享截止时间内并行探测启动/停机待确认队列深度，返回快照供内网诊断接口输出。
func Diagnostics(ctx context.Context, db *sql.DB, scanners *diagnostics.Scanners) diagnostics.SnapshotPayload {
	qCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	var starts, stops *diagnostics.QueueDepth
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		starts = diagnostics.QueryQueue(qCtx, db, "SELECT COUNT(*), MIN(sent_at) FROM charge_command WHERE status = 'sent'")
	}()
	go func() {
		defer wg.Done()
		stops = diagnostics.QueryQueue(qCtx, db, "SELECT COUNT(*), MIN(sent_at) FROM charge_stop_command WHERE status = 'sent'")
	}()
	wg.Wait()

	snap := diagnostics.NewSnapshotPayload(scanners.Snapshot())
	snap.RecordQueue("start_commands_sent", starts)
	snap.RecordQueue("stop_commands_unacked", stops)
	return snap
}

// MaintainSyncHistory 每小时触发一次同步退避历史清理任务，上下文取消时立即退出。
func MaintainSyncHistory(ctx context.Context, db *sql.DB, scanners *diagnostics.Scanners, purge func(context.Context, *sql.DB) error) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if ctx.Err() != nil {
			return
		}
		if err := scanners.Run("sync history cleanup", func() error {
			return purge(ctx, db)
		}); err != nil {
			slog.Warn("同步退避历史清理失败", "error", err)
		}
	}
}
