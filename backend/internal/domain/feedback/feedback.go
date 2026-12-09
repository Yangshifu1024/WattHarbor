// Package feedback 实现用户订单评价提交及后台列表、回复/关闭闭环审计。
package feedback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/kit/weburl"
	"wattharbor/internal/platform/mysql"
)

var (
	// ErrOrderNotFound 表示订单不存在或未完成不可评价。
	ErrOrderNotFound = errors.New("订单不存在或不可评价")
	// ErrAlreadyExists 表示该订单已评价过。
	ErrAlreadyExists = errors.New("该订单已评价")
	// ErrConflict 表示当前反馈状态不支持重复回复。
	ErrConflict = errors.New("当前记录状态不允许此操作，请刷新后重试")
)

// Submission 描述用户端提交的评价与建议载荷。
type Submission struct {
	Rating   int8     `json:"rating"`
	Category string   `json:"category"`
	Content  *string  `json:"content"`
	Images   []string `json:"images"`
}

// ReplyRequest 描述后台管理员回复或关闭反馈的请求载荷。
type ReplyRequest struct {
	Action       string  `json:"action"`
	ReplyContent *string `json:"reply_content"`
}

// Stored 描述后台评价列表中的单条持久化记录。
type Stored struct {
	ID           string          `json:"id"`
	UserID       string          `json:"user_id"`
	OrderID      *string         `json:"order_id"`
	DeviceID     *string         `json:"device_id"`
	Rating       *uint8          `json:"rating"`
	Category     string          `json:"category"`
	Content      *string         `json:"content"`
	Images       json.RawMessage `json:"images"`
	Status       string          `json:"status"`
	RepliedBy    *uint64         `json:"replied_by"`
	RepliedAt    *time.Time      `json:"replied_at"`
	ReplyContent *string         `json:"reply_content"`
	CreatedAt    time.Time       `json:"created_at"`
	DeletedAt    *time.Time      `json:"deleted_at"`
}

// ResolveUserOrderID 支持按数值主键或 `order_no` 解析用户本人订单 ID。
func ResolveUserOrderID(ctx context.Context, db *sql.DB, userID uint64, rawOrderID string) (uint64, error) {
	if rawOrderID != "" {
		allDigits := true
		for i := 0; i < len(rawOrderID); i++ {
			if rawOrderID[i] < '0' || rawOrderID[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			if id, err := strconv.ParseUint(rawOrderID, 10, 64); err == nil && id > 0 {
				return id, nil
			}
		}
	}
	var id uint64
	err := db.QueryRowContext(
		ctx,
		"SELECT id FROM charge_order WHERE order_no = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1",
		strings.TrimSpace(rawOrderID), userID,
	).Scan(&id)
	return id, err
}

// Validate 校验评价评分、分类、正文长度与 HTTPS 图片链接。
func (s Submission) Validate() string {
	if s.Rating < 1 || s.Rating > 5 || (s.Category != "rating" && s.Category != "complaint" && s.Category != "suggestion") {
		return "评分或反馈类型无效"
	}
	if s.Content != nil && utf8.RuneCountInString(*s.Content) > 2000 {
		return "反馈内容过长"
	}
	if len(s.Images) > 5 {
		return "图片最多 5 张"
	}
	for _, img := range s.Images {
		if !weburl.ValidHTTPS(img, 512) {
			return "图片链接必须为 HTTPS"
		}
	}
	return ""
}

// SaveUserFeedback 锁定已完成订单并原子插入单条评价。
func SaveUserFeedback(ctx context.Context, db *sql.DB, userID, orderID uint64, sub Submission) (uint64, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var deviceID, bizStatus string
	err = tx.QueryRowContext(
		ctx,
		`SELECT device_id, CAST(business_status AS CHAR) FROM charge_order
		 WHERE id = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE`,
		orderID, userID,
	).Scan(&deviceID, &bizStatus)
	if errors.Is(err, sql.ErrNoRows) || bizStatus != "completed" {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		return 0, ErrOrderNotFound
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM feedback WHERE order_id = ? AND deleted_at IS NULL)", orderID).Scan(&exists); err != nil {
		return 0, err
	}
	if exists {
		return 0, ErrAlreadyExists
	}

	var imgJSON any
	if sub.Images != nil {
		b, err := json.Marshal(sub.Images)
		if err != nil {
			return 0, err
		}
		imgJSON = string(b)
	}
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO feedback (user_id, order_id, device_id, rating, category, content, images_json, status)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'pending')`,
		userID, orderID, deviceID, sub.Rating, sub.Category, sub.Content, imgJSON,
	)
	if err != nil {
		return 0, err
	}
	fid, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return uint64(fid), nil
}

// ListAdmin 分页查询未删除的反馈评价列表。
func ListAdmin(ctx context.Context, db *sql.DB, page paging.Page, status string) ([]Stored, int64, error) {
	where := " FROM feedback WHERE deleted_at IS NULL"
	var args []any
	if status != "" {
		where += " AND status = ?"
		args = append(args, status)
	}
	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	query := `SELECT id, user_id, order_id, device_id, rating, CAST(category AS CHAR) AS category,
		 content, images_json, CAST(status AS CHAR) AS status, replied_by, replied_at,
		 reply_content, created_at, deleted_at` + where + " ORDER BY id DESC LIMIT ? OFFSET ?"
	rows, err := db.QueryContext(ctx, query, append(slices.Clone(args), page.Size, page.Offset())...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]Stored, 0)
	for rows.Next() {
		var s Stored
		var id, uid uint64
		var ordID, repBy sql.NullInt64
		var devID, content, imgs, repContent sql.NullString
		var rating sql.NullInt64
		var repAt, delAt sql.NullTime
		var createdAt time.Time
		if err := rows.Scan(
			&id, &uid, &ordID, &devID, &rating, &s.Category,
			&content, &imgs, &s.Status, &repBy, &repAt, &repContent, &createdAt, &delAt,
		); err != nil {
			return nil, 0, err
		}
		s.ID = strconv.FormatUint(id, 10)
		s.UserID = strconv.FormatUint(uid, 10)
		if ordID.Valid {
			v := strconv.FormatInt(ordID.Int64, 10)
			s.OrderID = &v
		}
		if devID.Valid {
			v := devID.String
			s.DeviceID = &v
		}
		if rating.Valid {
			v := uint8(rating.Int64)
			s.Rating = &v
		}
		if content.Valid {
			v := content.String
			s.Content = &v
		}
		if imgs.Valid && strings.TrimSpace(imgs.String) != "" && strings.TrimSpace(imgs.String) != "null" {
			s.Images = json.RawMessage(imgs.String)
		} else {
			s.Images = json.RawMessage("[]")
		}
		if repBy.Valid {
			v := uint64(repBy.Int64)
			s.RepliedBy = &v
		}
		if repAt.Valid {
			t := repAt.Time.UTC()
			s.RepliedAt = &t
		}
		if repContent.Valid {
			v := repContent.String
			s.ReplyContent = &v
		}
		s.CreatedAt = createdAt.UTC()
		if delAt.Valid {
			t := delAt.Time.UTC()
			s.DeletedAt = &t
		}
		items = append(items, s)
	}
	return items, total, rows.Err()
}

// Validate 校验后台回复或关闭指令参数。
func (r ReplyRequest) Validate() bool {
	switch r.Action {
	case "close":
		return true
	case "reply":
		return r.ReplyContent != nil &&
			strings.TrimSpace(*r.ReplyContent) != "" &&
			utf8.RuneCountInString(*r.ReplyContent) <= 2000
	default:
		return false
	}
}

// ApplyReply 在事务中回复或关闭反馈并写入审计日志。
func ApplyReply(ctx context.Context, db *sql.DB, actor audit.Actor, id uint64, reqID string, in ReplyRequest) error {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var before string
	if err := tx.QueryRowContext(
		ctx,
		"SELECT CAST(status AS CHAR) FROM feedback WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
		id,
	).Scan(&before); err != nil {
		return err
	}
	if in.Action == "close" && before == "closed" {
		return tx.Commit()
	}
	if in.Action != "close" && before != "pending" {
		return ErrConflict
	}

	var after map[string]any
	if in.Action == "close" {
		if _, err := tx.ExecContext(ctx, "UPDATE feedback SET status = 'closed' WHERE id = ?", id); err != nil {
			return err
		}
		after = map[string]any{"status": "closed"}
	} else {
		var now time.Time
		if err := tx.QueryRowContext(ctx, "SELECT UTC_TIMESTAMP(3)").Scan(&now); err != nil {
			return err
		}
		content := ""
		if in.ReplyContent != nil {
			content = *in.ReplyContent
		}
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE feedback SET status = 'processed', reply_content = ?, replied_by = ?, replied_at = ? WHERE id = ?",
			content, actor.ID, now.UTC(), id,
		); err != nil {
			return err
		}
		after = map[string]any{
			"status":        "processed",
			"reply_content": content,
			"replied_by":    actor.ID,
			"replied_at":    now.UTC().Format(time.RFC3339Nano),
		}
	}

	if err := audit.Append(ctx, tx, actor, audit.Change{
		Module:    "feedback",
		Action:    in.Action,
		TargetID:  id,
		RequestID: reqID,
		Before:    map[string]any{"status": before},
		After:     after,
	}); err != nil {
		return err
	}
	return tx.Commit()
}
