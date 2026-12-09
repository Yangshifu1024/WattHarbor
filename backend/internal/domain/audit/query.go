package audit

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
)

// LogEntity 是 `audit_log` 的单条审计记录；JSON 快照以字符串原样返回，可空列以 nil 表示，CreatedAt 为 UTC。
type LogEntity struct {
	ID         uint64    `json:"id"`
	ActorID    uint64    `json:"actor_id"`
	ActorName  string    `json:"actor_name"`
	Module     string    `json:"module"`
	Action     string    `json:"action"`
	TargetType *string   `json:"target_type"`
	TargetID   *string   `json:"target_id"`
	RequestID  *string   `json:"request_id"`
	ClientIP   *string   `json:"client_ip"`
	BeforeJSON *string   `json:"before_json"`
	AfterJSON  *string   `json:"after_json"`
	CreatedAt  time.Time `json:"created_at"`
}

// LogQueryRequest 是审计日志筛选条件；空字符串或 nil 表示不过滤，Actor 按操作人名模糊匹配，From/To 为闭区间。
type LogQueryRequest struct {
	Module     string
	Action     string
	Actor      string
	TargetType string
	From       *time.Time
	To         *time.Time
}

// ListLogs 按条件分页查询审计日志（ID 倒序），返回当前页（空页为非 nil 空切片）与总数。
func ListLogs(ctx context.Context, db *sql.DB, page paging.Page, f LogQueryRequest) ([]LogEntity, int64, error) {
	where := " FROM audit_log WHERE 1=1"
	var args []any
	for _, pair := range []struct {
		clause string
		val    string
	}{
		{" AND module = ?", f.Module},
		{" AND action = ?", f.Action},
		{" AND target_type = ?", f.TargetType},
	} {
		if pair.val != "" {
			where += pair.clause
			args = append(args, pair.val)
		}
	}
	if f.Actor != "" {
		where += " AND actor_name LIKE ? ESCAPE '!'"
		args = append(args, paging.LikePattern(f.Actor))
	}
	if f.From != nil {
		where += " AND created_at >= ?"
		args = append(args, dbtime.FormatMySQLParam(*f.From))
	}
	if f.To != nil {
		where += " AND created_at <= ?"
		args = append(args, dbtime.FormatMySQLParam(*f.To))
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := `SELECT id, actor_id, COALESCE(actor_name, ''), module, action, target_type, target_id, request_id, client_ip,
		 CAST(before_json AS CHAR) AS before_json, CAST(after_json AS CHAR) AS after_json, created_at` +
		where + " ORDER BY id DESC LIMIT ? OFFSET ?"
	qArgs := append(slices.Clone(args), page.Size, page.Offset())
	rows, err := db.QueryContext(ctx, query, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]LogEntity, 0)
	for rows.Next() {
		var entry LogEntity
		var targetType, targetID, reqID, clientIP, beforeJSON, afterJSON sql.NullString
		var createdAt time.Time
		if err := rows.Scan(
			&entry.ID, &entry.ActorID, &entry.ActorName, &entry.Module, &entry.Action,
			&targetType, &targetID, &reqID, &clientIP, &beforeJSON, &afterJSON, &createdAt,
		); err != nil {
			return nil, 0, err
		}
		if targetType.Valid {
			v := targetType.String
			entry.TargetType = &v
		}
		if targetID.Valid {
			v := targetID.String
			entry.TargetID = &v
		}
		if reqID.Valid {
			v := reqID.String
			entry.RequestID = &v
		}
		if clientIP.Valid {
			v := clientIP.String
			entry.ClientIP = &v
		}
		if beforeJSON.Valid {
			v := beforeJSON.String
			entry.BeforeJSON = &v
		}
		if afterJSON.Valid {
			v := afterJSON.String
			entry.AfterJSON = &v
		}
		entry.CreatedAt = createdAt.UTC()
		items = append(items, entry)
	}
	return items, total, rows.Err()
}
