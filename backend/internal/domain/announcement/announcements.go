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

	"go.laravel.com/db"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// AnnouncementEntity 是 `announcement` 表的 ORM 映射模型。
type AnnouncementEntity struct {
	ID          uint64     `db:"id"`
	Title       string     `db:"title"`
	TitleI18n   *string    `db:"title_i18n"`
	Content     string     `db:"content"`
	ContentI18n *string    `db:"content_i18n"`
	Scope       string     `db:"scope"`
	TargetIDs   *string    `db:"target_ids"`
	Priority    uint8      `db:"priority,default"`
	StartAt     time.Time  `db:"start_at"`
	EndAt       *time.Time `db:"end_at"`
	Status      string     `db:"status"`
	CreatedBy   uint64     `db:"created_by"`
	CreatedAt   time.Time  `db:"created_at"`
	UpdatedAt   time.Time  `db:"updated_at"`
	DeletedAt   *time.Time `db:"deleted_at"`
}

// TableName 返回公告表名。
func (AnnouncementEntity) TableName() string { return "announcement" }

// AdminListRequest 描述后台公告分页与筛选条件。
type AdminListRequest struct {
	DataScope scope.DataScope
	Page      paging.Page
	Status    string
	Scope     string
}

func activeAnnouncementQuery() *db.Query {
	return db.Table("announcement").
		WhereNull("deleted_at").
		WhereEq("status", "published").
		WhereRaw("start_at <= UTC_TIMESTAMP(3)").
		WhereGroup(func(q *db.Query) *db.Query {
			return q.WhereNull("end_at").OrWhereRaw("end_at >= UTC_TIMESTAMP(3)")
		})
}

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
		(p.Scope != "global" && p.Scope != "station") ||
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

func (p *PublishRequest) insertParams(start time.Time) (targetParam any, endAt any, err error) {
	if p.TargetIDs != nil {
		b, err := json.Marshal(p.TargetIDs)
		if err != nil {
			return nil, nil, err
		}
		targetParam = string(b)
	}
	if p.EndAt != nil {
		endAt = p.EndAt.UTC()
	}
	return targetParam, endAt, nil
}

// InsertCtx 通过 ctx 携带的事务或数据库连接保存已发布的公告并返回主键值。
func (p *PublishRequest) InsertCtx(ctx context.Context, actorID uint64, start time.Time) (uint64, error) {
	targetParam, endAt, err := p.insertParams(start)
	if err != nil {
		return 0, err
	}
	id, err := db.Table("announcement").InsertGetID(ctx, db.Values{
		"title":      p.Title,
		"content":    p.Content,
		"scope":      p.Scope,
		"target_ids": targetParam,
		"start_at":   start.UTC(),
		"end_at":     endAt,
		"status":     "published",
		"created_by": actorID,
	})
	if err != nil {
		return 0, err
	}
	return uint64(id), nil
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
func CountGlobalActive(ctx context.Context, sqlDB *sql.DB) (int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return 0, err
		}
	}
	return CountGlobalActiveCtx(ctx)
}

// CountGlobalActiveCtx 基于 ctx 携带的数据库连接统计当前处于有效期内的全局公告数量。
func CountGlobalActiveCtx(ctx context.Context) (int64, error) {
	total, err := activeAnnouncementQuery().WhereEq("scope", "global").Count(ctx)
	return int64(total), err
}

// ListActive 按全球或指定站点范围筛选有效公告并分页。
func ListActive(ctx context.Context, sqlDB *sql.DB, limit, offset uint32, stationID *uint64) ([]Public, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	return ListActiveCtx(ctx, limit, offset, stationID)
}

// ListActiveCtx 基于 ctx 携带的数据库连接按全局或指定站点范围筛选有效公告并分页。
func ListActiveCtx(ctx context.Context, limit, offset uint32, stationID *uint64) ([]Public, error) {
	q := activeAnnouncementQuery()
	if stationID != nil {
		// 公告目标以十进制字符串存储，匹配当前站点后才对可见公告分页。
		q = q.WhereRaw("(scope = 'global' OR (scope = 'station' AND ? MEMBER OF (target_ids)))", strconv.FormatUint(*stationID, 10))
	} else {
		q = q.WhereEq("scope", "global")
	}

	rows, err := q.
		Select("id", "title", "content", "start_at", "end_at").
		OrderByDesc("start_at").
		OrderByDesc("id").
		Limit(int(limit)).
		Offset(int(offset)).
		Get[AnnouncementEntity](ctx)
	if err != nil {
		return nil, err
	}

	items := make([]Public, 0, len(rows))
	for _, r := range rows {
		item := Public{
			ID:      r.ID,
			Title:   r.Title,
			Content: r.Content,
			StartAt: r.StartAt.UTC(),
		}
		if r.EndAt != nil {
			t := r.EndAt.UTC()
			item.EndAt = &t
		}
		items = append(items, item)
	}
	return items, nil
}

// ListAdmin 按状态与范围分页返回未删除的后台公告列表。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, req AdminListRequest) ([]Admin, int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	return ListAdminCtx(ctx, req)
}

// ListAdminCtx 基于 ctx 携带的数据库连接按状态与范围分页返回未删除的后台公告列表。
func ListAdminCtx(ctx context.Context, req AdminListRequest) ([]Admin, int64, error) {
	q := scopedAnnouncements(req.DataScope)
	if req.Status != "" {
		q = q.WhereEq("status", req.Status)
	}
	if req.Scope != "" {
		q = q.WhereEq("scope", req.Scope)
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	rows, err := q.
		Select("id", "title", "content").
		SelectRaw("CAST(scope AS CHAR) AS scope").
		Select("target_ids").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("start_at", "end_at").
		OrderByDesc("id").
		Limit(int(req.Page.Size)).
		Offset(int(req.Page.Offset())).
		Get[AnnouncementEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]Admin, 0, len(rows))
	for _, r := range rows {
		row := Admin{
			Public: Public{
				ID:      r.ID,
				Title:   r.Title,
				Content: r.Content,
				StartAt: r.StartAt.UTC(),
			},
			Scope:  r.Scope,
			Status: r.Status,
		}
		if r.EndAt != nil {
			t := r.EndAt.UTC()
			row.EndAt = &t
		}
		if r.TargetIDs != nil && strings.TrimSpace(*r.TargetIDs) != "" {
			row.TargetIDs = json.RawMessage(slices.Clone([]byte(*r.TargetIDs)))
		} else {
			row.TargetIDs = json.RawMessage("null")
		}
		items = append(items, row)
	}
	return items, int64(total), nil
}

func validText(s string, maxRunes int) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= maxRunes
}

// AllowsPublish 判断新目标是否全部属于操作者。厂商范围无法单独限制公告受众。
func (p PublishRequest) AllowsPublish(ds scope.DataScope) bool {
	if p.Scope == "global" {
		return ds.Unrestricted
	}
	if len(ds.VendorIDs()) != 0 || p.TargetIDs == nil {
		return false
	}
	for _, target := range *p.TargetIDs {
		id, err := strconv.ParseUint(target, 10, 64)
		if err != nil || id == 0 || strconv.FormatUint(id, 10) != target || !ds.AllowsStation(id) {
			return false
		}
	}
	return true
}

func scopedAnnouncements(ds scope.DataScope) *db.Query {
	q := db.Table("announcement").WhereNull("deleted_at")
	if len(ds.VendorIDs()) != 0 {
		return q.WhereRaw("1=0")
	}
	if filter, args := ds.RestrictStations("targets.station_id"); filter != "" {
		return q.WhereEq("scope", "station").WhereRaw(`JSON_LENGTH(target_ids)>0 AND NOT EXISTS (
			SELECT 1 FROM JSON_TABLE(target_ids, '$[*]' COLUMNS(station_id BIGINT UNSIGNED PATH '$')) targets
			WHERE NOT COALESCE((1=1`+filter+`), FALSE))`, args...)
	}
	return q
}

// LockAdminCtx 在事务中锁定并返回操作者可管理的公告及原状态。
func LockAdminCtx(ctx context.Context, id uint64, ds scope.DataScope) (AnnouncementEntity, error) {
	return scopedAnnouncements(ds).WhereEq("id", id).
		Select("id", "title", "content", "target_ids", "start_at", "end_at", "created_by").
		SelectRaw("CAST(scope AS CHAR) AS scope, CAST(status AS CHAR) AS status").
		LockForUpdate().First[AnnouncementEntity](ctx)
}

// UpdateAdminCtx 修改已锁定公告的内容或将其下线，保留创建人和原定时窗口的历史审计。
func UpdateAdminCtx(ctx context.Context, id uint64, p *PublishRequest, start time.Time) error {
	values := db.Values{"status": "expired"}
	if p != nil {
		targets, end, err := p.insertParams(start)
		if err != nil {
			return err
		}
		values = db.Values{"title": p.Title, "content": p.Content, "scope": p.Scope, "target_ids": targets,
			"start_at": start, "end_at": end}
	}
	_, err := db.Table("announcement").WhereEq("id", id).Update(ctx, values)
	return err
}
