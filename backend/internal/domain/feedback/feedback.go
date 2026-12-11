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

	"wattharbor/internal/domain/charging/orderscope"
	"wattharbor/internal/domain/identity/scope"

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

// UserFeedbackReply 描述用户端可见的订单评价与处理回复摘要。
type UserFeedbackReply struct {
	ID           string     `json:"id"`
	OrderNo      string     `json:"order_no,omitempty"`
	DeviceID     *string    `json:"device_id,omitempty"`
	Rating       *uint8     `json:"rating"`
	Category     string     `json:"category"`
	Content      *string    `json:"content"`
	Status       string     `json:"status"`
	ReplyContent *string    `json:"reply_content"`
	RepliedAt    *time.Time `json:"replied_at"`
	CreatedAt    time.Time  `json:"created_at"`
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

type userOrderFeedbackEntity struct {
	ID           uint64     `db:"id"`
	DeviceID     *string    `db:"device_id"`
	Rating       *int64     `db:"rating"`
	Category     string     `db:"category"`
	Content      *string    `db:"content"`
	Status       string     `db:"status"`
	RepliedAt    *time.Time `db:"replied_at"`
	ReplyContent *string    `db:"reply_content"`
	CreatedAt    time.Time  `db:"created_at"`
}

func (userOrderFeedbackEntity) TableName() string { return "feedback" }

type userFeedbackListEntity struct {
	ID           uint64     `db:"id"`
	OrderNo      *string    `db:"order_no"`
	DeviceID     *string    `db:"device_id"`
	Rating       *int64     `db:"rating"`
	Category     string     `db:"category"`
	Content      *string    `db:"content"`
	Status       string     `db:"status"`
	RepliedAt    *time.Time `db:"replied_at"`
	ReplyContent *string    `db:"reply_content"`
	CreatedAt    time.Time  `db:"created_at"`
}

func (userFeedbackListEntity) TableName() string { return "feedback" }

func toUserFeedbackReply(id uint64, orderNo, deviceID *string, rating *int64, category string, content *string, status string, replyContent *string, repliedAt *time.Time, createdAt time.Time) UserFeedbackReply {
	out := UserFeedbackReply{
		ID:           strconv.FormatUint(id, 10),
		DeviceID:     deviceID,
		Category:     category,
		Content:      content,
		Status:       status,
		ReplyContent: replyContent,
		CreatedAt:    createdAt.UTC(),
	}
	if orderNo != nil {
		out.OrderNo = *orderNo
	}
	if rating != nil {
		v := uint8(*rating)
		out.Rating = &v
	}
	if repliedAt != nil {
		t := repliedAt.UTC()
		out.RepliedAt = &t
	}
	return out
}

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

// GetUserOrderFeedback 读取当前用户指定订单最新一条未删除的评价与回复摘要；未评价时返回 nil, nil。
func GetUserOrderFeedback(ctx context.Context, sqlDB *sql.DB, userID, orderID uint64) (*UserFeedbackReply, error) {
	if userID == 0 || orderID == 0 {
		return nil, nil
	}
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	row, err := db.Table("feedback").
		Select("id", "device_id", "rating", "content", "replied_at", "reply_content", "created_at").
		SelectRaw("CAST(category AS CHAR) AS category").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("order_id", orderID).
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		OrderByDesc("id").
		Limit(1).
		First[userOrderFeedbackEntity](ctx)
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	item := toUserFeedbackReply(row.ID, nil, row.DeviceID, row.Rating, row.Category, row.Content, row.Status, row.ReplyContent, row.RepliedAt, row.CreatedAt)
	return &item, nil
}

// ListUser 分页查询当前用户提交的未删除评价反馈列表（关联订单号供跳转详情）。
func ListUser(ctx context.Context, sqlDB *sql.DB, userID uint64, page paging.Page, status string) ([]UserFeedbackReply, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	countQ := db.Table("feedback").
		WhereEq("user_id", userID).
		WhereNull("deleted_at")
	if status != "" {
		countQ = countQ.WhereEq("status", status)
	}
	total, err := countQ.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	q := db.Table("feedback as f").
		LeftJoinOn("charge_order as c", func(j *db.Query) *db.Query {
			return j.WhereColumn("c.id", "=", "f.order_id").WhereNull("c.deleted_at")
		}).
		WhereEq("f.user_id", userID).
		WhereNull("f.deleted_at")
	if status != "" {
		q = q.WhereEq("f.status", status)
	}
	rows, err := q.Select("f.id", "c.order_no", "f.device_id", "f.rating", "f.content", "f.replied_at", "f.reply_content", "f.created_at").
		SelectRaw("CAST(f.category AS CHAR) AS category").
		SelectRaw("CAST(f.status AS CHAR) AS status").
		OrderByDesc("f.id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[userFeedbackListEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]UserFeedbackReply, 0, len(rows))
	for _, r := range rows {
		items = append(items, toUserFeedbackReply(r.ID, r.OrderNo, r.DeviceID, r.Rating, r.Category, r.Content, r.Status, r.ReplyContent, r.RepliedAt, r.CreatedAt))
	}
	return items, int64(total), nil
}

// scopedFeedback 保留订单归属；没有订单的设备反馈按当前设备归属判断。
func scopedFeedback(q *db.Query, ds scope.DataScope) *db.Query {
	if ds.Unrestricted || (len(ds.StationIDs()) == 0 && len(ds.VendorIDs()) == 0) {
		return q
	}
	order := orderscope.Apply(db.Table("charge_order as scope_order").
		SelectRaw("1").
		WhereNull("scope_order.deleted_at").
		WhereRaw("(scope_order.id=feedback.order_id AND scope_order.user_id=feedback.user_id AND (feedback.device_id IS NULL OR feedback.device_id=scope_order.device_id))"),
		ds, "scope_order")
	device := db.Table("device_meta as d").SelectRaw("1").
		WhereColumn("d.live_device_id", "=", "feedback.device_id").
		WhereNull("d.deleted_at")
	if ids := ds.StationIDs(); len(ids) > 0 {
		device = device.WhereIn("d.station_id", ids)
	}
	if ids := ds.VendorIDs(); len(ids) > 0 {
		device = device.WhereIn("d.vendor_id", ids)
	}
	return q.WhereGroup(func(q *db.Query) *db.Query {
		return q.WhereGroup(func(q *db.Query) *db.Query {
			return q.WhereNotNull("feedback.order_id").WhereExists(order)
		}).OrWhereGroup(func(q *db.Query) *db.Query {
			return q.WhereNull("feedback.order_id").WhereExists(device)
		})
	})
}

// ListAdmin 分页查询未删除的反馈评价列表。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, page paging.Page, status, keyword string, ds scope.DataScope) ([]Stored, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	q := scopedFeedback(db.Table("feedback").WhereNull("deleted_at"), ds)
	if status != "" {
		q = q.WhereEq("status", status)
	}
	if keyword != "" {
		match := paging.LikePattern(keyword)
		q = q.WhereRaw("(device_id LIKE ? ESCAPE '!' OR content LIKE ? ESCAPE '!')", match, match)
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
func ApplyReply(ctx context.Context, sqlDB *sql.DB, actor audit.Actor, id uint64, reqID string, in ReplyRequest, ds scope.DataScope) error {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		before, err := scopedFeedback(db.Table("feedback"), ds).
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
