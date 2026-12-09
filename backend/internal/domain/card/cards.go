// Package card 提供在线卡的用户/后台绑定与状态变更、余额查询、设备刷卡起充与加时，以及 Gateway 卡事件队列同步。
package card

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"

	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// AdminListRequest 描述后台在线卡分页与筛选条件。
type AdminListRequest struct {
	Page   paging.Page
	CardNo string
	UserID *uint64
	Status string
}

var (
	// ErrCardBound 表示卡已被其他用户绑定或卡状态不允许直接覆盖。
	ErrCardBound = errors.New("当前记录状态不允许此操作，请刷新后重试: 卡已绑定，须先由原用户解绑")
	// ErrCardUnbound 表示已解绑卡片不能直接修改为其他在用状态，须走重新绑定流程。
	ErrCardUnbound = errors.New("当前记录状态不允许此操作，请刷新后重试")
)

// Card 表示用户端与后台列表展示的在线卡记录。
type Card struct {
	ID     uint64 `json:"id"`
	CardNo string `json:"card_no"`
	UserID string `json:"user_id"`
	Status string `json:"status"`
}

// ValidCardNumber 校验 1–19 位非零开头纯数字十进制卡号。
func ValidCardNumber(card string) bool {
	if len(card) < 1 || len(card) > 19 || card[0] == '0' {
		return false
	}
	for i := 0; i < len(card); i++ {
		if card[i] < '0' || card[i] > '9' {
			return false
		}
	}
	return true
}

// ListUser 查询用户本人名下尚未解绑的在线卡。
func ListUser(ctx context.Context, db *sql.DB, userID uint64) ([]Card, error) {
	rows, err := db.QueryContext(
		ctx,
		"SELECT id, card_no, user_id, CAST(status AS CHAR) AS status FROM online_card WHERE user_id = ? AND status <> 'unbound'",
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanCards(rows)
}

// ChangeUserStatus 允许用户对名下在线卡执行挂失（lost）或解绑（unbound）。
func ChangeUserStatus(ctx context.Context, db *sql.DB, cardNo string, userID uint64, status string) error {
	if len(cardNo) < 1 || len(cardNo) > 64 {
		return sql.ErrNoRows
	}
	for i := 0; i < len(cardNo); i++ {
		if cardNo[i] > 127 {
			return sql.ErrNoRows
		}
	}
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var cardID uint64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT id FROM online_card WHERE card_no = ? AND user_id = ? AND status <> 'unbound' FOR UPDATE",
		cardNo, userID,
	).Scan(&cardID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE online_card SET status = ? WHERE id = ?", status, cardID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO online_card_audit (card_id, actor_id, action, detail) VALUES (?, ?, ?, ?)",
		cardID, userID, "user_"+status, "用户主动"+status,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// ListAdmin 按卡号、用户编号与状态分页查询管理端在线卡记录。
func ListAdmin(ctx context.Context, db *sql.DB, req AdminListRequest) ([]Card, int64, error) {
	fromWhere := " FROM online_card WHERE 1=1"
	var args []any
	if req.CardNo != "" {
		fromWhere += " AND card_no LIKE ? ESCAPE '!'"
		args = append(args, paging.LikePattern(req.CardNo))
	}
	if req.UserID != nil {
		fromWhere += " AND user_id = ?"
		args = append(args, *req.UserID)
	}
	if req.Status != "" {
		fromWhere += " AND status = ?"
		args = append(args, req.Status)
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+fromWhere, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := db.QueryContext(
		ctx,
		"SELECT id, card_no, user_id, CAST(status AS CHAR) AS status"+fromWhere+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), req.Page.Size, req.Page.Offset())...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	items, err := scanCards(rows)
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// AdminBind 核验目标启用用户并原子绑定在线卡（支持同用户 active 幂等重放与 unbound 改绑）。
func AdminBind(ctx context.Context, db *sql.DB, actorID uint64, cardNo string, userID uint64, reason string) (uint64, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var hitUser uint64
	if err := tx.QueryRowContext(
		ctx,
		"SELECT id FROM `user` WHERE id = ? AND status = 'active' AND deleted_at IS NULL",
		userID,
	).Scan(&hitUser); err != nil {
		return 0, err
	}

	res, err := tx.ExecContext(
		ctx,
		"INSERT INTO online_card (card_no, user_id, status) VALUES (?, ?, 'active') ON DUPLICATE KEY UPDATE id = id",
		cardNo, userID,
	)
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	created := affected == 1

	var cardID, owner uint64
	var status string
	if err := tx.QueryRowContext(
		ctx,
		"SELECT id, user_id, CAST(status AS CHAR) FROM online_card WHERE card_no = ? FOR UPDATE",
		cardNo,
	).Scan(&cardID, &owner, &status); err != nil {
		return 0, err
	}
	if !created {
		if status != "unbound" {
			if owner == userID && status == "active" {
				if err := tx.Commit(); err != nil {
					return 0, err
				}
				return cardID, nil
			}
			return 0, ErrCardBound
		}
		if _, err := tx.ExecContext(ctx, "UPDATE online_card SET user_id = ?, status = 'active' WHERE id = ?", userID, cardID); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO online_card_audit (card_id, actor_id, action, detail) VALUES (?, ?, 'bind', ?)",
		cardID, actorID, reason,
	); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return cardID, nil
}

// AdminChangeStatus 在事务中调整在线卡状态并写入卡审计。
func AdminChangeStatus(ctx context.Context, db *sql.DB, actorID, cardID uint64, status, reason string) error {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var previous string
	if err := tx.QueryRowContext(ctx, "SELECT CAST(status AS CHAR) FROM online_card WHERE id = ? FOR UPDATE", cardID).Scan(&previous); err != nil {
		return err
	}
	if previous == "unbound" && status != "unbound" {
		return ErrCardUnbound
	}
	if _, err := tx.ExecContext(ctx, "UPDATE online_card SET status = ? WHERE id = ?", status, cardID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO online_card_audit (card_id, actor_id, action, detail) VALUES (?, ?, ?, ?)",
		cardID, actorID, status, reason,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func scanCards(rows *sql.Rows) ([]Card, error) {
	items := make([]Card, 0)
	for rows.Next() {
		var c Card
		var uid uint64
		if err := rows.Scan(&c.ID, &c.CardNo, &uid, &c.Status); err != nil {
			return nil, err
		}
		c.UserID = strconv.FormatUint(uid, 10)
		items = append(items, c)
	}
	return items, rows.Err()
}
