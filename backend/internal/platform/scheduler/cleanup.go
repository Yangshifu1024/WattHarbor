package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
)

const (
	historyRetentionDays    = 90
	cleanupBatchSize        = 1000
	cleanupMaxBatchesPerRun = 10
	historyCleanupLockName  = "wattharbor:history_cleanup"
)

type cleanupTarget struct {
	table string
	build func(cutoff string, limit int) *db.Query
}

// historyCleanupTargets 定义统一保留 90 天的历史日志与会话表清理规则。
// 条件仅覆盖已终结/已关闭的历史数据，避免误删运行中任务、在线会话或未处理告警。
var historyCleanupTargets = []cleanupTarget{
	{
		table: "task_execution_log",
		build: func(cutoff string, limit int) *db.Query {
			return db.Table("task_execution_log").
				WhereIn("status", []string{"success", "failed", "partial"}).
				WhereNotNull("finished_at").
				WhereLt("finished_at", cutoff).
				OrderBy("id").
				Limit(limit)
		},
	},
	{
		table: "device_session",
		build: func(cutoff string, limit int) *db.Query {
			return db.Table("device_session").
				WhereNotNull("ended_at").
				WhereLt("ended_at", cutoff).
				OrderBy("id").
				Limit(limit)
		},
	},
	{
		table: "alert_event",
		build: func(cutoff string, limit int) *db.Query {
			return db.Table("alert_event").
				WhereIn("status", []string{"resolved", "auto_resolved"}).
				WhereNotNull("resolved_at").
				WhereLt("resolved_at", cutoff).
				OrderBy("id").
				Limit(limit)
		},
	},
	{
		table: "audit_log",
		build: func(cutoff string, limit int) *db.Query {
			return db.Table("audit_log").
				WhereLt("created_at", cutoff).
				OrderBy("id").
				Limit(limit)
		},
	},
}

// CleanupHistory 在独立物理连接上获取非阻塞 MySQL 咨询锁后，分批清理超出 90 天保留期的
// 任务执行日志、已结束设备会话、已关闭告警与审计日志，返回本次删除总行数。
// 若其他实例正在执行清理（未取得锁），直接返回 (0, nil)。
func CleanupHistory(ctx context.Context, sqlDB *sql.DB, now time.Time) (uint64, error) {
	if sqlDB == nil {
		return 0, nil
	}
	lockConn, err := sqlDB.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("获取历史清理锁连接失败: %w", err)
	}
	defer func() { _ = lockConn.Close() }()

	var acquired sql.NullInt64
	if err := lockConn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", historyCleanupLockName).Scan(&acquired); err != nil {
		return 0, fmt.Errorf("申请历史清理锁失败: %w", err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		return 0, nil
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var released sql.NullInt64
		_ = lockConn.QueryRowContext(releaseCtx, "SELECT RELEASE_LOCK(?)", historyCleanupLockName).Scan(&released)
	}()

	dbCtx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return 0, err
	}
	return cleanupHistoryTables(dbCtx, now, historyRetentionDays, cleanupBatchSize, cleanupMaxBatchesPerRun)
}

// cleanupHistoryTables 对四张表执行两阶段按主键分批删除（先查 ID 再 IN 删除），
// 避免二级索引范围删持有长间隙锁，并通过 maxBatches 限制单轮删除规模以防写入抖动。
func cleanupHistoryTables(
	ctx context.Context,
	now time.Time,
	retentionDays, batchSize, maxBatches int,
) (uint64, error) {
	if batchSize <= 0 || maxBatches <= 0 {
		return 0, nil
	}
	cutoff := dbtime.FormatMySQLParam(now.UTC().AddDate(0, 0, -retentionDays))
	var totalDeleted uint64

	for _, target := range historyCleanupTargets {
		for range maxBatches {
			if ctx.Err() != nil {
				return totalDeleted, ctx.Err()
			}
			ids, err := target.build(cutoff, batchSize).Pluck[uint64](ctx, "id")
			if err != nil {
				return totalDeleted, fmt.Errorf("查询待清理 %s 失败: %w", target.table, err)
			}
			if len(ids) == 0 {
				break
			}
			aff, err := db.Table(target.table).WhereIn("id", ids).Delete(ctx)
			if err != nil {
				return totalDeleted, fmt.Errorf("清理 %s 失败: %w", target.table, err)
			}
			if aff > 0 {
				totalDeleted += uint64(aff)
			}
			if len(ids) < batchSize {
				break
			}
		}
	}
	return totalDeleted, nil
}
