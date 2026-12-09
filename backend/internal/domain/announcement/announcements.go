// Package announcement 提供全局/站点公告发布、列表与用户端生效公告查询。
package announcement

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

	"wattharbor/internal/kit/paging"
)

// AdminListRequest 描述后台公告分页与筛选条件。
type AdminListRequest struct {
	Page   paging.Page
	Status string
	Scope  string
}

const activeFilter = "deleted_at IS NULL AND status = 'published' AND start_at <= UTC_TIMESTAMP(3) AND (end_at IS NULL OR end_at >= UTC_TIMESTAMP(3))"

// Public 描述公开或站点范围内有效公告。
type Public struct {
	ID      uint64     `json:"id"`
	Title   string     `json:"title"`
	Content string     `json:"content"`
	StartAt time.Time  `json:"start_at"`
	EndAt   *time.Time `json:"end_at"`
}

// Admin 描述管理端公告列表条目。
type Admin struct {
	Public
	Scope     string          `json:"scope"`
	TargetIDs json.RawMessage `json:"target_ids"`
	Status    string          `json:"status"`
}

// PublishRequest 表示后台发布公告请求载荷。
type PublishRequest struct {
	Title     string     `json:"title"`
	Content   string     `json:"content"`
	Scope     string     `json:"scope"`
	TargetIDs *[]string  `json:"target_ids"`
	StartAt   *time.Time `json:"start_at"`
	EndAt     *time.Time `json:"end_at"`
}

// Validate 校验发布请求参数并返回生效开始时刻。
func (p *PublishRequest) Validate() (time.Time, error) {
	const required = "请填写标题、内容、有效时间和公告目标"
	if p.StartAt == nil || p.StartAt.Unix() == -62_135_596_800 {
		return time.Time{}, errors.New(required)
	}
	start := p.StartAt.UTC()
	var targets []string
	if p.TargetIDs != nil {
		targets = *p.TargetIDs
	}
	if !validText(p.Title, 128) ||
		!validText(p.Content, 20_000) ||
		(p.Scope != "global" && p.Scope != "station" && p.Scope != "city") ||
		(p.EndAt != nil && !p.EndAt.UTC().After(start)) ||
		(p.Scope != "global" && len(targets) == 0) {
		return time.Time{}, errors.New(required)
	}
	if len(targets) > 100 {
		return time.Time{}, errors.New("公告目标最多 100 项")
	}
	for _, t := range targets {
		if !validText(t, 64) {
			return time.Time{}, errors.New("公告目标无效")
		}
	}
	return start, nil
}

// Insert 在写事务中保存已发布的公告并返回主键值。
func (p *PublishRequest) Insert(ctx context.Context, tx *sql.Tx, actorID uint64, start time.Time) (uint64, error) {
	var targetParam any
	if p.TargetIDs != nil {
		b, err := json.Marshal(p.TargetIDs)
		if err != nil {
			return 0, err
		}
		targetParam = string(b)
	}
	var endAt any
	if p.EndAt != nil {
		endAt = p.EndAt.UTC()
	}
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO announcement (title, content, scope, target_ids, start_at, end_at, status, created_by)
		 VALUES (?, ?, ?, ?, ?, ?, 'published', ?)`,
		p.Title, p.Content, p.Scope, targetParam, start.UTC(), endAt, actorID,
	)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return uint64(id), err
}

// AuditSnapshot 构造写入审计日志的公告后快照。
func (p *PublishRequest) AuditSnapshot(actorID uint64) map[string]any {
	tJSON, _ := json.Marshal(p.TargetIDs)
	return map[string]any{
		"title":      p.Title,
		"content":    p.Content,
		"scope":      p.Scope,
		"target_ids": string(tJSON),
		"start_at":   p.StartAt,
		"end_at":     p.EndAt,
		"status":     "published",
		"created_by": actorID,
	}
}

// CountGlobalActive 统计当前处于有效期内的全局公告数量。
func CountGlobalActive(ctx context.Context, db *sql.DB) (int64, error) {
	var total int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM announcement WHERE "+activeFilter+" AND scope = 'global'").Scan(&total)
	return total, err
}

// ListActive 按全球或指定站点范围筛选有效公告并分页。
func ListActive(ctx context.Context, db *sql.DB, limit, offset uint32, stationID *uint64) ([]Public, error) {
	query := "SELECT id, title, content, CAST(scope AS CHAR) AS scope, target_ids, start_at, end_at FROM announcement WHERE " + activeFilter
	if stationID != nil {
		query += " AND scope IN ('global', 'station')"
	} else {
		query += " AND scope = 'global'"
	}
	query += " ORDER BY start_at DESC, id DESC LIMIT ? OFFSET ?"

	rows, err := db.QueryContext(ctx, query, limit, offset)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var stationStr string
	if stationID != nil {
		stationStr = strconv.FormatUint(*stationID, 10)
	}
	items := make([]Public, 0)
	for rows.Next() {
		var item Public
		var scopeStr string
		var targetsRaw sql.NullString
		var endAt sql.NullTime
		if err := rows.Scan(&item.ID, &item.Title, &item.Content, &scopeStr, &targetsRaw, &item.StartAt, &endAt); err != nil {
			return nil, err
		}
		item.StartAt = item.StartAt.UTC()
		if endAt.Valid {
			t := endAt.Time.UTC()
			item.EndAt = &t
		}
		visible := false
		switch scopeStr {
		case "global":
			visible = true
		case "station":
			if stationID != nil && targetsRaw.Valid {
				var vals []*string
				if json.Unmarshal([]byte(targetsRaw.String), &vals) == nil {
					for _, s := range vals {
						if s != nil && *s == stationStr {
							visible = true
							break
						}
					}
				}
			}
		}
		if visible {
			items = append(items, item)
		}
	}
	return items, rows.Err()
}

// ListAdmin 按状态与范围分页返回未删除的后台公告列表。
func ListAdmin(ctx context.Context, db *sql.DB, req AdminListRequest) ([]Admin, int64, error) {
	fromWhere := " FROM announcement WHERE deleted_at IS NULL"
	var args []any
	if req.Status != "" {
		fromWhere += " AND status = ?"
		args = append(args, req.Status)
	}
	if req.Scope != "" {
		fromWhere += " AND scope = ?"
		args = append(args, req.Scope)
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+fromWhere, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := db.QueryContext(
		ctx,
		`SELECT id, title, content, CAST(scope AS CHAR) AS scope, target_ids,
		 CAST(status AS CHAR) AS status, start_at, end_at`+fromWhere+` ORDER BY id DESC LIMIT ? OFFSET ?`,
		append(slices.Clone(args), req.Page.Size, req.Page.Offset())...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]Admin, 0)
	for rows.Next() {
		var row Admin
		var targets sql.NullString
		var endAt sql.NullTime
		if err := rows.Scan(&row.ID, &row.Title, &row.Content, &row.Scope, &targets, &row.Status, &row.StartAt, &endAt); err != nil {
			return nil, 0, err
		}
		row.StartAt = row.StartAt.UTC()
		if endAt.Valid {
			t := endAt.Time.UTC()
			row.EndAt = &t
		}
		if targets.Valid && strings.TrimSpace(targets.String) != "" {
			row.TargetIDs = json.RawMessage(slices.Clone([]byte(targets.String)))
		} else {
			row.TargetIDs = json.RawMessage("null")
		}
		items = append(items, row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

func validText(s string, maxRunes int) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= maxRunes
}
