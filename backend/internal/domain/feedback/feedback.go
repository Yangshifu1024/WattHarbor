// Package feedback 实现用户订单评价提交及后台列表、回复/关闭闭环审计。
package feedback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.laravel.com/db"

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

type feedbackOrderEntity struct {
	DeviceID       string `db:"device_id"`
	BusinessStatus string `db:"business_status"`
}

func (feedbackOrderEntity) TableName() string { return "charge_order" }

type feedbackStoredEntity struct {
	ID           uint64     `db:"id"`
	UserID       uint64     `db:"user_id"`
	OrderID      *int64     `db:"order_id"`
	DeviceID     *string    `db:"device_id"`
	Rating       *int64     `db:"rating"`
	Category     string     `db:"category"`
	Content      *string    `db:"content"`
	ImagesJSON   *string    `db:"images_json"`
	Status       string     `db:"status"`
	RepliedBy    *int64     `db:"replied_by"`
	RepliedAt    *time.Time `db:"replied_at"`
	ReplyContent *string    `db:"reply_content"`
	CreatedAt    time.Time  `db:"created_at"`
	DeletedAt    *time.Time `db:"deleted_at"`
}

func (feedbackStoredEntity) TableName() string { return "feedback" }

// ResolveUserOrderID 支持按数值主键或 `order_no` 解析用户本人订单 ID。
func ResolveUserOrderID(ctx context.Context, sqlDB *sql.DB, userID uint64, rawOrderID string) (uint64, error) {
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
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return 0, err
		}
	}
	return db.Table("charge_order").
		Select("id").
		WhereEq("order_no", strings.TrimSpace(rawOrderID)).
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		Limit(1).
		First[uint64](ctx)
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
func SaveUserFeedback(ctx context.Context, sqlDB *sql.DB, userID, orderID uint64, sub Submission) (uint64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return 0, err
		}
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(ctx context.Context) (uint64, error) {
		ord, err := db.Table("charge_order").
			Select("device_id").
			SelectRaw("CAST(business_status AS CHAR) AS business_status").
			WhereEq("id", orderID).
			WhereEq("user_id", userID).
			WhereNull("deleted_at").
			Limit(1).
			LockForUpdate().
			First[feedbackOrderEntity](ctx)
		if db.IsNotFound(err) || ord.BusinessStatus != "completed" {
			if err != nil && !db.IsNotFound(err) {
				return 0, err
			}
			return 0, ErrOrderNotFound
		}
		exists, err := db.Table("feedback").
			WhereEq("order_id", orderID).
			WhereNull("deleted_at").
			Exists(ctx)
		if err != nil {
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
		fid, err := db.Table("feedback").InsertGetID(ctx, db.Values{
			"user_id":     userID,
			"order_id":    orderID,
			"device_id":   ord.DeviceID,
			"rating":      sub.Rating,
			"category":    sub.Category,
			"content":     sub.Content,
			"images_json": imgJSON,
			"status":      "pending",
		})
		if err != nil {
			return 0, err
		}
		return uint64(fid), nil
	})
}

// ListAdmin 分页查询未删除的反馈评价列表。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, page paging.Page, status string) ([]Stored, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	q := db.Table("feedback").WhereNull("deleted_at")
	if status != "" {
		q = q.WhereEq("status", status)
	}
	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.Select("id", "user_id", "order_id", "device_id", "rating", "content", "images_json", "replied_by", "replied_at", "reply_content", "created_at", "deleted_at").
		SelectRaw("CAST(category AS CHAR) AS category").
		SelectRaw("CAST(status AS CHAR) AS status").
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[feedbackStoredEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]Stored, 0, len(rows))
	for _, r := range rows {
		s := Stored{
			ID:           strconv.FormatUint(r.ID, 10),
			UserID:       strconv.FormatUint(r.UserID, 10),
			DeviceID:     r.DeviceID,
			Category:     r.Category,
			Content:      r.Content,
			Status:       r.Status,
			ReplyContent: r.ReplyContent,
			CreatedAt:    r.CreatedAt.UTC(),
		}
		if r.OrderID != nil {
			v := strconv.FormatInt(*r.OrderID, 10)
			s.OrderID = &v
		}
		if r.Rating != nil {
			v := uint8(*r.Rating)
			s.Rating = &v
		}
		if r.ImagesJSON != nil && strings.TrimSpace(*r.ImagesJSON) != "" && strings.TrimSpace(*r.ImagesJSON) != "null" {
			s.Images = json.RawMessage(*r.ImagesJSON)
		} else {
			s.Images = json.RawMessage("[]")
		}
		if r.RepliedBy != nil {
			v := uint64(*r.RepliedBy)
			s.RepliedBy = &v
		}
		if r.RepliedAt != nil {
			t := r.RepliedAt.UTC()
			s.RepliedAt = &t
		}
		if r.DeletedAt != nil {
			t := r.DeletedAt.UTC()
			s.DeletedAt = &t
		}
		items = append(items, s)
	}
	return items, int64(total), nil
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
func ApplyReply(ctx context.Context, sqlDB *sql.DB, actor audit.Actor, id uint64, reqID string, in ReplyRequest) error {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		before, err := db.Table("feedback").
			SelectRaw("CAST(status AS CHAR) AS status").
			WhereEq("id", id).
			WhereNull("deleted_at").
			LockForUpdate().
			First[string](ctx)
		if err != nil {
			return err
		}
		if in.Action == "close" && before == "closed" {
			return nil
		}
		if in.Action != "close" && before != "pending" {
			return ErrConflict
		}

		var after map[string]any
		if in.Action == "close" {
			if _, err := db.Table("feedback").
				WhereEq("id", id).
				Update(ctx, db.Values{"status": "closed"}); err != nil {
				return err
			}
			after = map[string]any{"status": "closed"}
		} else {
			now, err := db.SelectOne[time.Time](ctx, "SELECT UTC_TIMESTAMP(3)")
			if err != nil {
				return err
			}
			content := ""
			if in.ReplyContent != nil {
				content = *in.ReplyContent
			}
			if _, err := db.Table("feedback").
				WhereEq("id", id).
				Update(ctx, db.Values{
					"status":        "processed",
					"reply_content": content,
					"replied_by":    actor.ID,
					"replied_at":    now.UTC(),
				}); err != nil {
				return err
			}
			after = map[string]any{
				"status":        "processed",
				"reply_content": content,
				"replied_by":    actor.ID,
				"replied_at":    now.UTC().Format(time.RFC3339Nano),
			}
		}

		return audit.AppendCtx(ctx, actor, audit.Change{
			Module:    "feedback",
			Action:    in.Action,
			TargetID:  id,
			RequestID: reqID,
			Before:    map[string]any{"status": before},
			After:     after,
		})
	})
}
