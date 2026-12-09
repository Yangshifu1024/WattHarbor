package station

import (
	"context"
	"database/sql"
	"slices"
	"strconv"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
)

// adminStationFields 为管理端站点列投影；经纬度以 CHAR 读出后在 Go 侧解析，避免 DECIMAL 精度丢失。
const adminStationFields = `SELECT id, name, address, CAST(longitude AS CHAR) AS longitude,
 CAST(latitude AS CHAR) AS latitude, CAST(status AS CHAR) AS status, contact_phone FROM station`

// AdminEntity 是管理端站点表映射，同时作为接口出参与审计快照。
// Address、ContactPhone 为 nil 表示库内为 NULL；经纬度单位为度（WGS84）。
type AdminEntity struct {
	ID           uint64  `json:"id"`
	Name         string  `json:"name"`
	Address      *string `json:"address"`
	Longitude    float64 `json:"longitude"`
	Latitude     float64 `json:"latitude"`
	Status       string  `json:"status"`
	ContactPhone *string `json:"contact_phone"`
}

// AdminListRequest 是管理端站点分页查询条件；Status、Keyword 为空表示不过滤。
type AdminListRequest struct {
	Scope   scope.DataScope
	Status  string
	Keyword string
	Limit   uint32
	Offset  uint32
}

func scanAdmin(scanner interface {
	Scan(dest ...any) error
}) (AdminEntity, error) {
	var item AdminEntity
	var addr, phone sql.NullString
	var lonStr, latStr string
	if err := scanner.Scan(&item.ID, &item.Name, &addr, &lonStr, &latStr, &item.Status, &phone); err != nil {
		return AdminEntity{}, err
	}
	lon, err := strconv.ParseFloat(lonStr, 64)
	if err != nil {
		return AdminEntity{}, err
	}
	lat, err := strconv.ParseFloat(latStr, 64)
	if err != nil {
		return AdminEntity{}, err
	}
	item.Longitude = lon
	item.Latitude = lat
	if addr.Valid {
		v := addr.String
		item.Address = &v
	}
	if phone.Valid {
		v := phone.String
		item.ContactPhone = &v
	}
	return item, nil
}

// FindAdmin 按主键读取未删除站点；lock 为 true 时追加 FOR UPDATE，须在事务内调用。
// 记录不存在时返回 sql.ErrNoRows。
func FindAdmin(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, id uint64, lock bool) (AdminEntity, error) {
	query := adminStationFields + " WHERE id = ? AND deleted_at IS NULL"
	if lock {
		query += " FOR UPDATE"
	}
	return scanAdmin(q.QueryRowContext(ctx, query, id))
}

// ListAdmin 按数据范围、状态与关键词分页查询未删除站点，按 ID 倒序。
// 返回当前页（无数据时为空切片）与过滤后的总数。
func ListAdmin(ctx context.Context, db *sql.DB, req AdminListRequest) ([]AdminEntity, int64, error) {
	where := " WHERE deleted_at IS NULL"
	var args []any
	frag, sArgs := req.Scope.RestrictStations("id")
	where += frag
	args = append(args, sArgs...)
	if req.Status != "" {
		where += " AND status = ?"
		args = append(args, req.Status)
	}
	if req.Keyword != "" {
		pat := paging.LikePattern(req.Keyword)
		where += " AND (name LIKE ? ESCAPE '!' OR address LIKE ? ESCAPE '!')"
		args = append(args, pat, pat)
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM station"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(
		ctx,
		adminStationFields+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), req.Limit, req.Offset)...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]AdminEntity, 0)
	for rows.Next() {
		item, err := scanAdmin(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// InsertAdmin 在调用方事务内新建站点（忽略 e.ID），返回自增主键。
func InsertAdmin(ctx context.Context, tx *sql.Tx, e AdminEntity) (uint64, error) {
	res, err := tx.ExecContext(
		ctx,
		"INSERT INTO station (name, address, longitude, latitude, status, contact_phone) VALUES (?, ?, ?, ?, ?, ?)",
		e.Name, e.Address, e.Longitude, e.Latitude, e.Status, e.ContactPhone,
	)
	if err != nil {
		return 0, err
	}
	lastID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return uint64(lastID), nil
}

// UpdateAdmin 在调用方事务内按 e.ID 覆盖站点资料；调用方须已用 FindAdmin(lock=true) 锁定该行。
func UpdateAdmin(ctx context.Context, tx *sql.Tx, e AdminEntity) error {
	_, err := tx.ExecContext(
		ctx,
		"UPDATE station SET name = ?, address = ?, longitude = ?, latitude = ?, status = ?, contact_phone = ? WHERE id = ?",
		e.Name, e.Address, e.Longitude, e.Latitude, e.Status, e.ContactPhone, e.ID,
	)
	return err
}
