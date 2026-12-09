// Package card 提供在线卡的用户/后台绑定与状态变更、余额查询、设备刷卡起充与加时，以及 Gateway 卡事件队列同步。
package card

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"go.laravel.com/db"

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

type cardRowEntity struct {
	ID     uint64 `db:"id"`
	CardNo string `db:"card_no"`
	UserID uint64 `db:"user_id"`
	Status string `db:"status"`
}

func toCards(rows []cardRowEntity) []Card {
	items := make([]Card, 0, len(rows))
	for _, r := range rows {
		items = append(items, Card{
			ID:     r.ID,
			CardNo: r.CardNo,
			UserID: strconv.FormatUint(r.UserID, 10),
			Status: r.Status,
		})
	}
	return items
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
func ListUser(ctx context.Context, sqlDB *sql.DB, userID uint64) ([]Card, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, err
	}
	rows, err := db.Table("online_card").
		Select("id", "card_no", "user_id").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("user_id", userID).
		WhereNe("status", "unbound").
		Get[cardRowEntity](ctx)
	if err != nil {
		return nil, err
	}
	return toCards(rows), nil
}

// ChangeUserStatus 允许用户对名下在线卡执行挂失（lost）或解绑（unbound）。
func ChangeUserStatus(ctx context.Context, sqlDB *sql.DB, cardNo string, userID uint64, status string) error {
	if len(cardNo) < 1 || len(cardNo) > 64 {
		return sql.ErrNoRows
	}
	for i := 0; i < len(cardNo); i++ {
		if cardNo[i] > 127 {
			return sql.ErrNoRows
		}
	}
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return err
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		cardID, err := db.Table("online_card").
			WhereEq("card_no", cardNo).
			WhereEq("user_id", userID).
			WhereNe("status", "unbound").
			LockForUpdate().
			Value[uint64](ctx, "id")
		if err != nil {
			return err
		}
		if _, err := db.Table("online_card").WhereEq("id", cardID).Update(ctx, db.Values{
			"status": status,
		}); err != nil {
			return err
		}
		return db.Table("online_card_audit").Insert(ctx, db.Values{
			"card_id":  cardID,
			"actor_id": userID,
			"action":   "user_" + status,
			"detail":   "用户主动" + status,
		})
	})
}

// ListAdmin 按卡号、用户编号与状态分页查询管理端在线卡记录。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, req AdminListRequest) ([]Card, int64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return nil, 0, err
	}
	q := db.Table("online_card")
	if req.CardNo != "" {
		q = q.WhereRaw("card_no LIKE ? ESCAPE '!'", paging.LikePattern(req.CardNo))
	}
	if req.UserID != nil {
		q = q.WhereEq("user_id", *req.UserID)
	}
	if req.Status != "" {
		q = q.WhereEq("status", req.Status)
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.
		Select("id", "card_no", "user_id").
		SelectRaw("CAST(status AS CHAR) AS status").
		OrderByDesc("id").
		Limit(int(req.Page.Size)).
		Offset(int(req.Page.Offset())).
		Get[cardRowEntity](ctx)
	if err != nil {
		return nil, 0, err
	}
	return toCards(rows), int64(total), nil
}

// AdminBind 核验目标启用用户并原子绑定在线卡（支持同用户 active 幂等重放与 unbound 改绑）。
func AdminBind(ctx context.Context, sqlDB *sql.DB, actorID uint64, cardNo string, userID uint64, reason string) (uint64, error) {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return 0, err
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (uint64, error) {
		if _, err := db.Table("user").
			WhereEq("id", userID).
			WhereEq("status", "active").
			WhereNull("deleted_at").
			Value[uint64](ctx, "id"); err != nil {
			return 0, err
		}

		res, err := db.Exec(
			ctx,
			"INSERT INTO online_card (card_no, user_id, status) VALUES (?, ?, 'active') ON DUPLICATE KEY UPDATE id = id",
			cardNo, userID,
		)
		if err != nil {
			return 0, err
		}
		affected, _ := res.RowsAffected()
		created := affected == 1

		card, err := db.Table("online_card").
			Select("id", "user_id").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("card_no", cardNo).
			LockForUpdate().
			First[cardRowEntity](ctx)
		if err != nil {
			return 0, err
		}
		if !created {
			if card.Status != "unbound" {
				if card.UserID == userID && card.Status == "active" {
					return card.ID, nil
				}
				return 0, ErrCardBound
			}
			if _, err := db.Table("online_card").WhereEq("id", card.ID).Update(ctx, db.Values{
				"user_id": userID,
				"status":  "active",
			}); err != nil {
				return 0, err
			}
		}
		if err := db.Table("online_card_audit").Insert(ctx, db.Values{
			"card_id":  card.ID,
			"actor_id": actorID,
			"action":   "bind",
			"detail":   reason,
		}); err != nil {
			return 0, err
		}
		return card.ID, nil
	})
}

// AdminChangeStatus 在事务中调整在线卡状态并写入卡审计。
func AdminChangeStatus(ctx context.Context, sqlDB *sql.DB, actorID, cardID uint64, status, reason string) error {
	ctx, err := mysql.EnsureContext(ctx, sqlDB)
	if err != nil {
		return err
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		previous, err := db.Table("online_card").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("id", cardID).
			LockForUpdate().
			Value[string](ctx, "status")
		if err != nil {
			return err
		}
		if previous == "unbound" && status != "unbound" {
			return ErrCardUnbound
		}
		if _, err := db.Table("online_card").WhereEq("id", cardID).Update(ctx, db.Values{
			"status": status,
		}); err != nil {
			return err
		}
		return db.Table("online_card_audit").Insert(ctx, db.Values{
			"card_id":  cardID,
			"actor_id": actorID,
			"action":   status,
			"detail":   reason,
		})
	})
}
