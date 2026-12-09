package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// PendingStart 判断指定启动命令是否仍未向 Central 报告执行结果（并对其加行锁）。
func PendingStart(ctx context.Context, tx *sql.Tx, key string) (bool, error) {
	var reported bool
	err := tx.QueryRowContext(
		ctx,
		`SELECT result_reported FROM charge_command WHERE command_id = ? LIMIT 1 FOR UPDATE`,
		key,
	).Scan(&reported)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !reported, nil
}

// PendingEnd 判断指定结束设备事件是否仍未被 Central 确认处理（并对其加行锁）。
func PendingEnd(ctx context.Context, tx *sql.Tx, id uint64) (bool, error) {
	var processed sql.NullTime
	err := tx.QueryRowContext(
		ctx,
		`SELECT processed_at FROM device_event WHERE id = ? LIMIT 1 FOR UPDATE`,
		id,
	).Scan(&processed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !processed.Valid, nil
}

// PurgeSyncHistory 清理超过 30 天且源记录已完成或缺失的同步投递退避记录，每轮最多处理 500 条。
func PurgeSyncHistory(ctx context.Context, db *sql.DB) error {
	cutoff := mysqlTime(time.Now().UTC().AddDate(0, 0, -30))
	type candidate struct {
		kind string
		key  string
	}
	var candidates []candidate
	if err := func() error {
		rows, err := db.QueryContext(
			ctx,
			`SELECT CAST(r.kind AS CHAR), r.delivery_key FROM sync_delivery_retry r WHERE r.updated_at < ?
			 AND ((r.kind = 'start' AND NOT EXISTS (SELECT 1 FROM charge_command c
			     WHERE c.command_id = CONVERT(r.delivery_key USING utf8mb4) COLLATE utf8mb4_bin AND NOT c.result_reported))
			 OR (r.kind = 'end' AND NOT EXISTS (SELECT 1 FROM device_event e
			     WHERE e.id = CAST(r.delivery_key AS UNSIGNED) AND e.processed_at IS NULL)))
			 ORDER BY r.updated_at, r.kind, r.delivery_key LIMIT 500`,
			cutoff,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.kind, &c.key); err != nil {
				return err
			}
			candidates = append(candidates, c)
		}
		return rows.Err()
	}(); err != nil {
		return err
	}

	for _, c := range candidates {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		var pending bool
		if c.kind == "start" {
			pending, err = PendingStart(ctx, tx, c.key)
		} else {
			id, parseErr := strconv.ParseUint(c.key, 10, 64)
			if parseErr != nil || id == 0 || strconv.FormatUint(id, 10) != c.key {
				_ = tx.Rollback()
				return errors.New("结束事件投递编号无效")
			}
			pending, err = PendingEnd(ctx, tx, id)
		}
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if !pending {
			if _, err := tx.ExecContext(
				ctx,
				`DELETE FROM sync_delivery_retry WHERE kind = ? AND delivery_key = ? AND updated_at < ?`,
				c.kind, c.key, cutoff,
			); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
