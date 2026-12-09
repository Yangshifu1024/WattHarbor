package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"wattharbor/internal/kit/dbtime"
)

const (
	historyRetentionDays    = 90
	cleanupBatchSize        = 1000
	cleanupMaxBatchesPerRun = 10
	historyCleanupLockName  = "wattharbor:history_cleanup"
)

type cleanupTarget struct {
	table      string
	selectStmt string
}

// historyCleanupTargets 定义统一保留 90 天的历史日志与会话表清理规则。
// 条件仅覆盖已终结/已关闭的历史数据，避免误删运行中任务、在线会话或未处理告警。
var historyCleanupTargets = []cleanupTarget{
	{
		table: "task_execution_log",
		selectStmt: `SELECT id FROM task_execution_log
		 WHERE status IN ('success', 'failed', 'partial') AND finished_at IS NOT NULL AND finished_at < ?
		 ORDER BY id LIMIT ?`,
	},
	{
		table: "device_session",
		selectStmt: `SELECT id FROM device_session
		 WHERE ended_at IS NOT NULL AND ended_at < ?
		 ORDER BY id LIMIT ?`,
	},
	{
		table: "alert_event",
		selectStmt: `SELECT id FROM alert_event
		 WHERE status IN ('resolved', 'auto_resolved') AND resolved_at IS NOT NULL AND resolved_at < ?
		 ORDER BY id LIMIT ?`,
	},
	{
		table: "audit_log",
		selectStmt: `SELECT id FROM audit_log
		 WHERE created_at < ?
		 ORDER BY id LIMIT ?`,
	},
}

// CleanupHistory 在独立物理连接上获取非阻塞 MySQL 咨询锁后，分批清理超出 90 天保留期的
// 任务执行日志、已结束设备会话、已关闭告警与审计日志，返回本次删除总行数。
// 若其他实例正在执行清理（未取得锁），直接返回 (0, nil)。
func CleanupHistory(ctx context.Context, db *sql.DB, now time.Time) (uint64, error) {
	if db == nil {
		return 0, nil
	}
	lockConn, err := db.Conn(ctx)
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

	return cleanupHistoryTables(ctx, db, now, historyRetentionDays, cleanupBatchSize, cleanupMaxBatchesPerRun)
}

// cleanupHistoryTables 对四张表执行两阶段按主键分批删除（先查 ID 再 IN 删除），
// 避免二级索引范围删持有长间隙锁，并通过 maxBatches 限制单轮删除规模以防写入抖动。
func cleanupHistoryTables(
	ctx context.Context,
	db *sql.DB,
	now time.Time,
	retentionDays, batchSize, maxBatches int,
) (uint64, error) {
	if db == nil || batchSize <= 0 || maxBatches <= 0 {
		return 0, nil
	}
	cutoff := dbtime.FormatMySQLParam(now.UTC().AddDate(0, 0, -retentionDays))
	var totalDeleted uint64

	for _, target := range historyCleanupTargets {
		for range maxBatches {
			if ctx.Err() != nil {
				return totalDeleted, ctx.Err()
			}
			ids, err := selectExpiredIDs(ctx, db, target.selectStmt, cutoff, batchSize)
			if err != nil {
				return totalDeleted, fmt.Errorf("查询待清理 %s 失败: %w", target.table, err)
			}
			if len(ids) == 0 {
				break
			}
			deleted, err := deleteByIDs(ctx, db, target.table, ids)
			if err != nil {
				return totalDeleted, fmt.Errorf("清理 %s 失败: %w", target.table, err)
			}
			totalDeleted += deleted
			if len(ids) < batchSize {
				break
			}
		}
	}
	return totalDeleted, nil
}

func selectExpiredIDs(ctx context.Context, db *sql.DB, query, cutoff string, limit int) ([]uint64, error) {
	rows, err := db.QueryContext(ctx, query, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	ids := make([]uint64, 0)
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

func deleteByIDs(ctx context.Context, db *sql.DB, table string, ids []uint64) (uint64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	placeholders := strings.Repeat("?, ", len(ids)-1) + "?"
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	// table 来自静态白名单 historyCleanupTargets；ids 通过逐值占位符绑定。
	res, err := db.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE id IN (%s)", table, placeholders), args...)
	if err != nil {
		return 0, err
	}
	aff, _ := res.RowsAffected()
	if aff < 0 {
		return 0, nil
	}
	return uint64(aff), nil
}
