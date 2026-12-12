package station

import (
	"context"
	"database/sql"
	"strconv"

	"go.laravel.com/db"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// AdminEntity 是管理端站点表映射，同时作为接口出参与审计快照。
// Address、ContactPhone 为 nil 表示库内为 NULL；经纬度单位为度（WGS84）。
type AdminEntity struct {
	ID               uint64  `json:"id" db:"id"`
	Name             string  `json:"name" db:"name"`
	Address          *string `json:"address" db:"address"`
	Longitude        float64 `json:"longitude" db:"longitude"`
	Latitude         float64 `json:"latitude" db:"latitude"`
	Status           string  `json:"status" db:"status"`
	InsuranceEnabled bool    `json:"insurance_enabled" db:"insurance_enabled"`
	ContactPhone     *string `json:"contact_phone" db:"contact_phone"`
}

// TableName 返回站点表名。
func (AdminEntity) TableName() string { return "station" }

// AdminListRequest 是管理端站点分页查询条件；Status、Keyword 为空表示不过滤。
type AdminListRequest struct {
	Scope   scope.DataScope
	Status  string
	Keyword string
	Limit   uint32
	Offset  uint32
}

func (r stationScanEntity) toAdminEntity() (AdminEntity, error) {
	lon, err := strconv.ParseFloat(r.Longitude, 64)
	if err != nil {
		return AdminEntity{}, err
	}
	lat, err := strconv.ParseFloat(r.Latitude, 64)
	if err != nil {
		return AdminEntity{}, err
	}
	return AdminEntity{
		ID:               r.ID,
		Name:             r.Name,
		Address:          r.Address,
		Longitude:        lon,
		Latitude:         lat,
		Status:           r.Status,
		InsuranceEnabled: r.InsuranceEnabled,
		ContactPhone:     r.ContactPhone,
	}, nil
}

func adminValues(e AdminEntity) db.Values {
	return db.Values{
		"name":              e.Name,
		"address":           e.Address,
		"longitude":         e.Longitude,
		"latitude":          e.Latitude,
		"status":            e.Status,
		"insurance_enabled": e.InsuranceEnabled,
		"contact_phone":     e.ContactPhone,
	}
}

// FindAdmin 按主键读取未删除站点；lock 为 true 时追加 FOR UPDATE，须在事务内调用。
// 记录不存在时返回 sql.ErrNoRows。
func FindAdmin(ctx context.Context, sqlDB *sql.DB, id uint64, lock bool) (AdminEntity, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return AdminEntity{}, err
		}
	}
	return FindAdminCtx(ctx, id, lock)
}

// FindAdminCtx 基于 ctx 携带的事务或数据库连接按主键读取未删除站点；lock 为 true 时追加 FOR UPDATE。
func FindAdminCtx(ctx context.Context, id uint64, lock bool) (AdminEntity, error) {
	return findAdminCtx(ctx, id, lock, scope.DataScope{Unrestricted: true})
}

// FindScopedAdmin 按当前站点及厂商数据范围读取未删除站点。
func FindScopedAdmin(ctx context.Context, connection *sql.DB, id uint64, ds scope.DataScope) (AdminEntity, error) {
	ctx, err := mysql.EnsureContext(ctx, connection)
	if err != nil {
		return AdminEntity{}, err
	}
	return findAdminCtx(ctx, id, false, ds)
}

func findAdminCtx(ctx context.Context, id uint64, lock bool, ds scope.DataScope) (AdminEntity, error) {
	q := selectStationCols(ds.ApplyStationsQuery(db.Table("station"), "station")).
		WhereEq("id", id).
		WhereNull("deleted_at")
	if lock {
		q = q.LockForUpdate()
	}
	row, err := q.First[stationScanEntity](ctx)
	if err != nil {
		return AdminEntity{}, err
	}
	return row.toAdminEntity()
}

// ListAdmin 按数据范围、状态与关键词分页查询未删除站点，按 ID 倒序。
// 返回当前页（无数据时为空切片）与过滤后的总数。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, req AdminListRequest) ([]AdminEntity, int64, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	return ListAdminCtx(ctx, req)
}

// ListAdminCtx 基于 ctx 携带的数据库连接按数据范围、状态与关键词分页查询未删除站点。
func ListAdminCtx(ctx context.Context, req AdminListRequest) ([]AdminEntity, int64, error) {
	q := req.Scope.ApplyStationsQuery(db.Table("station").WhereNull("deleted_at"), "station")
	if req.Status != "" {
		q = q.WhereEq("status", req.Status)
	}
	if req.Keyword != "" {
		pat := paging.LikePattern(req.Keyword)
		q = q.WhereGroup(func(g *db.Query) *db.Query {
			return g.WhereRaw("name LIKE ? ESCAPE '!'", pat).
				OrWhereRaw("address LIKE ? ESCAPE '!'", pat)
		})
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := selectStationCols(q).
		OrderByDesc("id").
		Limit(int(req.Limit)).
		Offset(int(req.Offset)).
		Get[stationScanEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]AdminEntity, 0, len(rows))
	for _, r := range rows {
		item, err := r.toAdminEntity()
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	return items, int64(total), nil
}

// InsertAdminCtx 在 ctx 携带的事务内新建站点（忽略 e.ID），返回自增主键。
func InsertAdminCtx(ctx context.Context, e AdminEntity) (uint64, error) {
	id, err := db.Table("station").InsertGetID(ctx, adminValues(e))
	if err != nil {
		return 0, err
	}
	return uint64(id), nil
}

// UpdateAdminCtx 在 ctx 携带的事务内按 e.ID 覆盖站点资料；调用方须已用 FindAdminCtx(lock=true) 锁定该行。
func UpdateAdminCtx(ctx context.Context, e AdminEntity) error {
	_, err := db.Table("station").
		WhereEq("id", e.ID).
		Update(ctx, adminValues(e))
	return err
}
