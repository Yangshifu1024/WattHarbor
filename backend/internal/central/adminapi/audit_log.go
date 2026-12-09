package adminapi

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.laravel.com/web"

	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

type auditLogEntry struct {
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

func (s *Service) handleAuditLogsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermAuditRead); err != nil {
		return respondAuthFailure(r, err)
	}
	rawQuery := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(rawQuery, 20, 1_000_000)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	q := func(key string) string {
		val, _ := paging.QueryFirst(rawQuery, key)
		return val
	}
	if utf8.RuneCountInString(strings.TrimSpace(q("keyword"))) > 128 || q("status") != "" {
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	from, err := dbtime.ParseOptionalRFC3339(q("from"))
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	to, err := dbtime.ParseOptionalRFC3339(q("to"))
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}

	items, total, err := s.listAuditLogs(r.Context(), page, auditLogFilter{
		module: q("module"),
		action: q("action"),
		actor:  q("actor"),
		target: q("target_type"),
		from:   from,
		to:     to,
	})
	if err != nil {
		slog.Warn("后台审计读取未完成", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

type auditLogFilter struct {
	module string
	action string
	actor  string
	target string
	from   *time.Time
	to     *time.Time
}

func (s *Service) listAuditLogs(ctx context.Context, page paging.Page, f auditLogFilter) ([]auditLogEntry, int64, error) {
	where := " FROM audit_log WHERE 1=1"
	var args []any
	for _, pair := range []struct {
		clause string
		val    string
	}{
		{" AND module = ?", f.module},
		{" AND action = ?", f.action},
		{" AND target_type = ?", f.target},
	} {
		if pair.val != "" {
			where += pair.clause
			args = append(args, pair.val)
		}
	}
	if f.actor != "" {
		where += " AND actor_name LIKE ? ESCAPE '!'"
		args = append(args, paging.LikePattern(f.actor))
	}
	if f.from != nil {
		where += " AND created_at >= ?"
		args = append(args, dbtime.FormatMySQLParam(*f.from))
	}
	if f.to != nil {
		where += " AND created_at <= ?"
		args = append(args, dbtime.FormatMySQLParam(*f.to))
	}

	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*)"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := `SELECT id, actor_id, COALESCE(actor_name, ''), module, action, target_type, target_id, request_id, client_ip,
		 CAST(before_json AS CHAR) AS before_json, CAST(after_json AS CHAR) AS after_json, created_at` +
		where + " ORDER BY id DESC LIMIT ? OFFSET ?"
	qArgs := append(slices.Clone(args), page.Size, page.Offset())
	rows, err := s.db.QueryContext(ctx, query, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]auditLogEntry, 0)
	for rows.Next() {
		var entry auditLogEntry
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
