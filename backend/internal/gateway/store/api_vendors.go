package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"go.laravel.com/db"
)

func vendorSelect() *db.Query {
	return db.Table("vendor").
		Select("id", "vendor_code", "vendor_name", "adapter_class").
		SelectRaw("CAST(protocol AS CHAR) AS protocol").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("enabled_at", "created_at", "updated_at")
}

func applyVendorFilter(q *db.Query, in VendorListRequest) *db.Query {
	q = q.WhereNull("deleted_at")
	if in.Keyword != "" {
		esc := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(in.Keyword)
		pattern := "%" + esc + "%"
		q = q.WhereRaw("(vendor_code LIKE ? ESCAPE '!' OR vendor_name LIKE ? ESCAPE '!')", pattern, pattern)
	}
	if in.Status != "" {
		q = q.WhereEq("status", in.Status)
	}
	if len(in.IDs) > 0 {
		q = q.WhereIn("id", in.IDs)
	}
	return q
}

var (
	// ErrVendorCodeImmutable 表示更新时试图修改厂商编码。
	ErrVendorCodeImmutable = errors.New("vendor code immutable")
	// ErrVendorInUse 表示厂商已有设备，不可修改适配器或连接协议。
	ErrVendorInUse = errors.New("vendor in use")
	// ErrVendorUnsupported 表示适配器与连接协议组合不受当前网关支持。
	ErrVendorUnsupported = errors.New("vendor unsupported")
)

// VendorEntity 是 vendor 表的一行；时间均为 UTC，EnabledAt 为 nil 表示从未启用。
type VendorEntity struct {
	ID           uint64     `json:"id"`
	VendorCode   string     `json:"vendor_code"`
	VendorName   string     `json:"vendor_name"`
	AdapterClass string     `json:"adapter_class"`
	Protocol     string     `json:"protocol"`
	Status       string     `json:"status"`
	EnabledAt    *time.Time `json:"enabled_at"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// VendorRequest 是创建/更新厂商的入参（已由调用方校验格式）。
type VendorRequest struct {
	VendorCode   string `json:"vendor_code"`
	VendorName   string `json:"vendor_name"`
	AdapterClass string `json:"adapter_class"`
	Protocol     string `json:"protocol"`
	Status       string `json:"status"`
}

// Supported 报告适配器与协议组合是否受当前网关支持（仅 dc589 + tcp）。
func (v VendorRequest) Supported() bool {
	return v.AdapterClass == "dc589" && v.Protocol == "tcp"
}

func scanVendor(scanner interface{ Scan(dest ...any) error }) (VendorEntity, error) {
	var e VendorEntity
	var enabledAt sql.NullTime
	var createdAt, updatedAt time.Time
	if err := scanner.Scan(
		&e.ID, &e.VendorCode, &e.VendorName, &e.AdapterClass, &e.Protocol,
		&e.Status, &enabledAt, &createdAt, &updatedAt,
	); err != nil {
		return VendorEntity{}, err
	}
	if enabledAt.Valid {
		t := enabledAt.Time.UTC()
		e.EnabledAt = &t
	}
	e.CreatedAt = createdAt.UTC()
	e.UpdatedAt = updatedAt.UTC()
	return e, nil
}

// VendorListRequest 是厂商分页查询条件：Keyword 模糊匹配编码或名称（空为不过滤），
// Status 为空不过滤，IDs 为空不过滤；Page 从 1 开始。
type VendorListRequest struct {
	Keyword  string
	Status   string
	IDs      []uint64
	Page     uint64
	PageSize uint64
}

// ListVendors 按主键倒序分页读取未删除厂商，并返回满足条件的总数。IN 列表逐值绑定。
func ListVendors(ctx context.Context, sqlDB *sql.DB, in VendorListRequest) ([]VendorEntity, int64, error) {
	_, countSQL, countArgs, err := builderSQL(ctx, sqlDB, applyVendorFilter(db.Table("vendor"), in).SelectRaw("COUNT(*)"))
	if err != nil {
		return nil, 0, err
	}
	var total int64
	if err := sqlDB.QueryRowContext(ctx, countSQL, countArgs...).Scan(&total); err != nil {
		return nil, 0, err
	}

	_, listSQL, listArgs, err := builderSQL(ctx, sqlDB, applyVendorFilter(vendorSelect(), in).
		OrderByDesc("id").Limit(int(in.PageSize)).Offset(int((in.Page-1)*in.PageSize)))
	if err != nil {
		return nil, 0, err
	}
	rows, err := sqlDB.QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]VendorEntity, 0)
	for rows.Next() {
		e, err := scanVendor(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// VendorByID 读取未删除厂商；不存在时返回 sql.ErrNoRows。
func VendorByID(ctx context.Context, sqlDB *sql.DB, id uint64) (VendorEntity, error) {
	_, text, args, err := builderSQL(ctx, sqlDB, vendorSelect().WhereNull("deleted_at").WhereEq("id", id).Limit(1))
	if err != nil {
		return VendorEntity{}, err
	}
	return scanVendor(sqlDB.QueryRowContext(ctx, text, args...))
}

// CreateVendor 在事务内创建厂商（启用状态同时记录启用时间）并锁定回读新行。
// 编码重复时返回 MySQL 1062 错误。
func CreateVendor(ctx context.Context, db *sql.DB, in VendorRequest) (VendorEntity, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return VendorEntity{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO vendor (vendor_code, vendor_name, adapter_class, protocol, status, enabled_at)
		 VALUES (?, ?, ?, ?, ?, IF(?, UTC_TIMESTAMP(3), NULL))`,
		in.VendorCode, in.VendorName, in.AdapterClass, in.Protocol, in.Status, in.Status == "enabled",
	)
	if err != nil {
		return VendorEntity{}, err
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return VendorEntity{}, err
	}
	e, err := lockVendorTx(ctx, tx, uint64(newID))
	if err != nil {
		return VendorEntity{}, err
	}
	if err := tx.Commit(); err != nil {
		return VendorEntity{}, err
	}
	return e, nil
}

// UpdateVendor 在事务内锁定并更新厂商：编码不可修改（ErrVendorCodeImmutable）；
// 修改适配器或协议时要求厂商无设备（ErrVendorInUse）且新组合受支持（ErrVendorUnsupported）。
// 由停用转为启用时刷新启用时间。厂商不存在返回 sql.ErrNoRows。
func UpdateVendor(ctx context.Context, db *sql.DB, id uint64, in VendorRequest) (VendorEntity, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return VendorEntity{}, err
	}
	defer func() { _ = tx.Rollback() }()

	orig, err := lockVendorTx(ctx, tx, id)
	if err != nil {
		return VendorEntity{}, err
	}
	if orig.VendorCode != in.VendorCode {
		return VendorEntity{}, ErrVendorCodeImmutable
	}
	if orig.AdapterClass != in.AdapterClass || orig.Protocol != in.Protocol {
		var refs int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM device WHERE vendor_id = ?`, id).Scan(&refs); err != nil {
			return VendorEntity{}, err
		}
		if refs > 0 {
			return VendorEntity{}, ErrVendorInUse
		}
		if !in.Supported() {
			return VendorEntity{}, ErrVendorUnsupported
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE vendor SET vendor_name = ?, adapter_class = ?, protocol = ?, status = ?, updated_at = UTC_TIMESTAMP(3),
		 enabled_at = IF(?, UTC_TIMESTAMP(3), enabled_at) WHERE id = ? AND deleted_at IS NULL`,
		in.VendorName, in.AdapterClass, in.Protocol, in.Status,
		in.Status == "enabled" && orig.Status != "enabled", id,
	); err != nil {
		return VendorEntity{}, err
	}
	e, err := lockVendorTx(ctx, tx, id)
	if err != nil {
		return VendorEntity{}, err
	}
	if err := tx.Commit(); err != nil {
		return VendorEntity{}, err
	}
	return e, nil
}

func lockVendorTx(ctx context.Context, tx *sql.Tx, id uint64) (VendorEntity, error) {
	// 锁定必须留在当前事务上。语句本身没有外部片段，FOR UPDATE 不能交给会新开连接的 Update。
	const lockSQL = `SELECT id, vendor_code, vendor_name, adapter_class, CAST(protocol AS CHAR) AS protocol,
		CAST(status AS CHAR) AS status, enabled_at, created_at, updated_at
		FROM vendor WHERE deleted_at IS NULL AND id = ? LIMIT 1 FOR UPDATE`
	return scanVendor(tx.QueryRowContext(ctx, lockSQL, id))
}
