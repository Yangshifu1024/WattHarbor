package audit

import (
	"context"
	"database/sql"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// LogEntity 是 `audit_log` 的单条审计记录；JSON 快照以字符串原样返回，可空列以 nil 表示，CreatedAt 为 UTC。
type LogEntity struct {
	ID         uint64    `json:"id" db:"id"`
	ActorID    uint64    `json:"actor_id" db:"actor_id"`
	ActorName  string    `json:"actor_name" db:"actor_name"`
	Module     string    `json:"module" db:"module"`
	Action     string    `json:"action" db:"action"`
	TargetType *string   `json:"target_type" db:"target_type"`
	TargetID   *string   `json:"target_id" db:"target_id"`
	RequestID  *string   `json:"request_id" db:"request_id"`
	ClientIP   *string   `json:"client_ip" db:"client_ip"`
	BeforeJSON *string   `json:"before_json" db:"before_json"`
	AfterJSON  *string   `json:"after_json" db:"after_json"`
	CreatedAt  time.Time `json:"created_at" db:"created_at"`
}

// TableName 返回审计日志表名。
func (LogEntity) TableName() string { return "audit_log" }

// LogQueryRequest 是审计日志筛选条件；空字符串或 nil 表示不过滤，Actor 按操作人名模糊匹配，From/To 为闭区间。
type LogQueryRequest struct {
	Keyword    string
	Module     string
	Action     string
	Actor      string
	TargetType string
	From       *time.Time
	To         *time.Time
}

// ListLogs 按条件分页查询审计日志（ID 倒序），返回当前页（空页为非 nil 空切片）与总数。
func ListLogs(ctx context.Context, sqlDB *sql.DB, page paging.Page, f LogQueryRequest) ([]LogEntity, int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	return ListLogsCtx(ctx, page, f)
}

// ListLogsCtx 基于 ctx 携带的数据库连接按条件分页查询审计日志（ID 倒序）。
func ListLogsCtx(ctx context.Context, page paging.Page, f LogQueryRequest) ([]LogEntity, int64, error) {
	q := db.Table("audit_log")
	for _, pair := range []struct {
		col string
		val string
	}{
		{"module", f.Module},
		{"action", f.Action},
		{"target_type", f.TargetType},
	} {
		if pair.val != "" {
			q = q.WhereEq(pair.col, pair.val)
		}
	}
	if f.Keyword != "" {
		match := paging.LikePattern(f.Keyword)
		q = q.WhereRaw("(actor_name LIKE ? ESCAPE '!' OR request_id LIKE ? ESCAPE '!' OR target_id LIKE ? ESCAPE '!')", match, match, match)
	}
	if f.Actor != "" {
		q = q.WhereRaw("actor_name LIKE ? ESCAPE '!'", paging.LikePattern(f.Actor))
	}
	if f.From != nil {
		q = q.WhereGe("created_at", dbtime.FormatMySQLParam(*f.From))
	}
	if f.To != nil {
		q = q.WhereLe("created_at", dbtime.FormatMySQLParam(*f.To))
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	items, err := q.
		Select("id", "actor_id").
		SelectRaw("COALESCE(actor_name, '') AS actor_name").
		Select("module", "action", "target_type", "target_id", "request_id", "client_ip").
		SelectRaw("CAST(before_json AS CHAR) AS before_json, CAST(after_json AS CHAR) AS after_json").
		Select("created_at").
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[LogEntity](ctx)
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = make([]LogEntity, 0)
	}
	for i := range items {
		items[i].CreatedAt = items[i].CreatedAt.UTC()
	}
	return items, int64(total), nil
}
