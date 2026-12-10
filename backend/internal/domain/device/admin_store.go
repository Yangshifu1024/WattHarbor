package device

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

const (
	adminDeviceFields = `SELECT d.id, d.device_id, d.station_id, d.vendor_id, d.model, d.serial_no,
 CAST(d.status AS CHAR) AS status, d.warranty_until, d.tags_json, d.updated_at, d.charge_mode,
 d.protocol_adapter, s.name AS station_name`
	adminDeviceFrom = ` FROM device_meta d
 LEFT JOIN station s ON s.id = d.station_id AND s.deleted_at IS NULL
 WHERE d.deleted_at IS NULL`

	// importConflictMsg 与接口层通用冲突提示保持一致。
	importConflictMsg = "当前记录状态不允许此操作，请刷新后重试"
	// dc589MaxPortCount 为 DC589 协议单台设备的最大端口数。
	dc589MaxPortCount = 20
)

// AdminEntity 是管理端设备档案（device_meta 联查站点名），同时作为接口出参与审计快照。
// 指针字段为 nil 表示库内为 NULL 或尚无运行态数据；时间均为 UTC 毫秒精度。
// VendorName、在线、心跳、信号、端口与能力字段由接口层按 Gateway 运行态补全，库内不存储。
type AdminEntity struct {
	ID                    uint64     `json:"id"`
	DeviceID              string     `json:"device_id"`
	StationID             *uint64    `json:"station_id"`
	StationName           *string    `json:"station_name"`
	VendorID              *uint64    `json:"vendor_id"`
	VendorName            *string    `json:"vendor_name"`
	Online                bool       `json:"online"`
	LastHeartbeatAt       *time.Time `json:"last_heartbeat_at"`
	SignalStrength        *uint8     `json:"signal_strength"`
	SignalAt              *time.Time `json:"signal_at"`
	Ports                 []Port     `json:"ports"`
	RuntimeAvailable      bool       `json:"runtime_available"`
	Model                 *string    `json:"model"`
	SerialNo              *string    `json:"serial_no"`
	WarrantyUntil         *time.Time `json:"warranty_until"`
	Tags                  []string   `json:"tags"`
	Status                string     `json:"status"`
	UpdatedAt             time.Time  `json:"updated_at"`
	ProtocolAdapter       string     `json:"protocol_adapter"`
	ChargeMode            string     `json:"charge_mode"`
	ReportsEnergy         bool       `json:"reports_energy"`
	ReportsSegmentedPower bool       `json:"reports_segmented_power"`
}

// AdminListRequest 是管理端设备分页查询条件；StationID/OnlineFilter 为 nil、Status/Keyword 为空表示不过滤。
type AdminListRequest struct {
	Scope           scope.DataScope
	StationID       *uint64
	Status          string
	Keyword         string
	OnlineFilter    *bool
	OnlineDeviceIDs []string
	Limit           uint32
	Offset          uint32
}

type adminDeviceEntity struct {
	ID              uint64     `db:"id"`
	DeviceID        string     `db:"device_id"`
	StationID       *int64     `db:"station_id"`
	StationName     *string    `db:"station_name"`
	VendorID        *int64     `db:"vendor_id"`
	Model           *string    `db:"model"`
	SerialNo        *string    `db:"serial_no"`
	Status          string     `db:"status"`
	WarrantyUntil   *time.Time `db:"warranty_until"`
	TagsJSON        *string    `db:"tags_json"`
	UpdatedAt       time.Time  `db:"updated_at"`
	ChargeMode      string     `db:"charge_mode"`
	ProtocolAdapter string     `db:"protocol_adapter"`
}

func (adminDeviceEntity) TableName() string { return "device_meta" }

func (row adminDeviceEntity) toAdminEntity() AdminEntity {
	d := AdminEntity{
		ID:              row.ID,
		DeviceID:        row.DeviceID,
		StationName:     row.StationName,
		Model:           row.Model,
		SerialNo:        row.SerialNo,
		Status:          row.Status,
		UpdatedAt:       dbtime.UTCMillis(row.UpdatedAt),
		ChargeMode:      row.ChargeMode,
		ProtocolAdapter: row.ProtocolAdapter,
		Ports:           []Port{},
		Tags:            []string{},
	}
	if row.StationID != nil && *row.StationID > 0 {
		v := uint64(*row.StationID)
		d.StationID = &v
	}
	if row.VendorID != nil && *row.VendorID > 0 {
		v := uint64(*row.VendorID)
		d.VendorID = &v
	}
	if row.WarrantyUntil != nil {
		t := dbtime.UTCMillis(*row.WarrantyUntil)
		d.WarrantyUntil = &t
	}
	if row.TagsJSON != nil && *row.TagsJSON != "" {
		var parsed []*string
		if json.Unmarshal([]byte(*row.TagsJSON), &parsed) == nil {
			for _, p := range parsed {
				if p != nil {
					d.Tags = append(d.Tags, *p)
				} else {
					d.Tags = append(d.Tags, "")
				}
			}
		}
	}
	return d
}

// FindAdmin 按设备编号（live_device_id）在数据范围内读取未删除设备；
// lock 为 true 时追加 FOR UPDATE OF d，须在事务内调用。不存在或越权时返回匹配 sql.ErrNoRows 的错误。
func FindAdmin(ctx context.Context, sqlDB *sql.DB, deviceID string, ds scope.DataScope, lock bool) (AdminEntity, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return AdminEntity{}, err
		}
	}
	return FindAdminCtx(ctx, deviceID, ds, lock)
}

// FindAdminCtx 在当前上下文中按设备编号（live_device_id）与数据范围读取未删除设备；
// lock 为 true 时在事务内追加 FOR UPDATE OF d。不存在或越权时返回匹配 sql.ErrNoRows 的错误。
func FindAdminCtx(ctx context.Context, deviceID string, ds scope.DataScope, lock bool) (AdminEntity, error) {
	scFrag, scArgs := ds.RestrictDevices("d")
	query := adminDeviceFields + adminDeviceFrom + " AND d.live_device_id = ?" + scFrag
	if lock && db.From(ctx).Dialect() != db.SQLite {
		query += " FOR UPDATE OF d"
	}
	args := append([]any{deviceID}, scArgs...)
	row, err := db.SelectOne[adminDeviceEntity](ctx, query, args...)
	if err != nil {
		return AdminEntity{}, err
	}
	return row.toAdminEntity(), nil
}

// ListAdmin 按数据范围、站点、状态与关键词分页查询未删除设备，按 ID 倒序。
// 返回当前页（无数据时为空切片）与过滤后的总数；运行态字段未补全。
func ListAdmin(ctx context.Context, sqlDB *sql.DB, req AdminListRequest) ([]AdminEntity, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	q := db.Table("device_meta as d").
		LeftJoinOn("station as s", func(j *db.Query) *db.Query {
			return j.WhereColumn("s.id", "=", "d.station_id").WhereNull("s.deleted_at")
		}).
		WhereNull("d.deleted_at")
	if scFrag, scArgs := req.Scope.RestrictDevices("d"); scFrag != "" {
		q = q.WhereRaw(strings.TrimPrefix(scFrag, " AND "), scArgs...)
	}
	if req.StationID != nil {
		q = q.WhereEq("d.station_id", *req.StationID)
	}
	if req.Status != "" {
		q = q.WhereEq("d.status", req.Status)
	}
	if req.Keyword != "" {
		pat := paging.LikePattern(req.Keyword)
		q = q.WhereGroup(func(g *db.Query) *db.Query {
			return g.WhereRaw("d.device_id LIKE ? ESCAPE '!'", pat).
				OrWhereRaw("d.model LIKE ? ESCAPE '!'", pat).
				OrWhereRaw("s.name LIKE ? ESCAPE '!'", pat)
		})
	}
	if req.OnlineFilter != nil {
		if *req.OnlineFilter {
			if len(req.OnlineDeviceIDs) == 0 {
				return []AdminEntity{}, 0, nil
			}
			q = q.WhereIn("d.device_id", req.OnlineDeviceIDs)
		} else if len(req.OnlineDeviceIDs) > 0 {
			placeholders := make([]string, len(req.OnlineDeviceIDs))
			args := make([]any, len(req.OnlineDeviceIDs))
			for i, id := range req.OnlineDeviceIDs {
				placeholders[i] = "?"
				args[i] = id
			}
			q = q.WhereRaw("d.device_id NOT IN ("+strings.Join(placeholders, ", ")+")", args...)
		}
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.Select("d.id", "d.device_id", "d.station_id", "d.vendor_id", "d.model", "d.serial_no", "d.warranty_until", "d.tags_json", "d.updated_at", "d.charge_mode", "d.protocol_adapter", "s.name AS station_name").
		SelectRaw("CAST(d.status AS CHAR) AS status").
		OrderByDesc("d.id").
		Limit(int(req.Limit)).
		Offset(int(req.Offset)).
		Get[adminDeviceEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]AdminEntity, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.toAdminEntity())
	}
	return items, int64(total), nil
}

// UpdateAdminStatusCtx 在当前上下文事务内更新设备运营状态与 updated_at（UTC 毫秒）；
// 调用方须已用 FindAdminCtx(lock=true) 锁定该行。
func UpdateAdminStatusCtx(ctx context.Context, id uint64, status string, updatedAt time.Time) error {
	_, err := db.Table("device_meta").
		WhereEq("id", id).
		Update(ctx, db.Values{
			"status":     status,
			"updated_at": dbtime.FormatMySQLParam(updatedAt),
		})
	return err
}

// UpdateAdminProfileCtx 在当前上下文事务内覆盖设备资料；model、serialNo、warranty 为 nil 时写入 NULL，
// tags 以 JSON 数组存储。调用方须已用 FindAdminCtx(lock=true) 锁定该行。
func UpdateAdminProfileCtx(
	ctx context.Context,
	id uint64,
	model, serialNo *string,
	warranty *time.Time,
	tags []string,
	updatedAt time.Time,
) error {
	tagsJSON, err := json.Marshal(tags)
	if err != nil {
		return err
	}
	var wParam any
	if warranty != nil {
		wParam = dbtime.FormatMySQLParam(*warranty)
	}
	_, err = db.Table("device_meta").
		WhereEq("id", id).
		Update(ctx, db.Values{
			"model":          model,
			"serial_no":      serialNo,
			"warranty_until": wParam,
			"tags_json":      string(tagsJSON),
			"updated_at":     dbtime.FormatMySQLParam(updatedAt),
		})
	return err
}

// ImportErrorKind 区分设备导入的业务拒绝类别，由接口层映射为状态码与业务码。
type ImportErrorKind uint8

const (
	// ImportInvalid 表示导入参数无效。
	ImportInvalid ImportErrorKind = iota + 1
	// ImportConflict 表示与已登记的导入批次或设备身份冲突。
	ImportConflict
	// ImportPricingConflict 表示设备无法执行目标站点当前计费方式。
	ImportPricingConflict
)

// ImportError 是设备导入的业务拒绝，Message 可直接展示给管理员。
type ImportError struct {
	Kind    ImportErrorKind
	Message string
}

func (e *ImportError) Error() string { return e.Message }

// ImportDeviceRequest 是导入批次中的单台设备；同一结构序列化存入 device_import.request_json
// 与 device_import_identity.request_json，重放时按值比较判定幂等。
type ImportDeviceRequest struct {
	ProtocolAdapter       string  `json:"protocol_adapter"`
	DeviceID              string  `json:"device_id"`
	VendorID              uint64  `json:"vendor_id"`
	StationID             uint64  `json:"station_id"`
	PortCount             uint8   `json:"port_count"`
	Model                 *string `json:"model"`
	ChargeMode            string  `json:"charge_mode"`
	ReportsEnergy         bool    `json:"reports_energy"`
	ReportsSegmentedPower bool    `json:"reports_segmented_power"`
}

// ValidatePorts 校验协议端口上限；dc589 超过 20 路时返回 ImportInvalid。
func (d ImportDeviceRequest) ValidatePorts() error {
	if d.ProtocolAdapter == "dc589" && d.PortCount > dc589MaxPortCount {
		return &ImportError{Kind: ImportInvalid, Message: "dc589 设备最多支持 20 路端口"}
	}
	return nil
}

// ImportRequest 是一次设备导入批次；ImportID 为调用方生成的 UUID，作为幂等凭据。
type ImportRequest struct {
	ImportID string                `json:"import_id"`
	Devices  []ImportDeviceRequest `json:"devices"`
}

// ImportJobEntity 是 device_import 批次记录；LastError 为 nil 表示无失败原因。
type ImportJobEntity struct {
	ImportID  string  `json:"import_id" db:"import_id"`
	Status    string  `json:"status" db:"status"`
	LastError *string `json:"last_error" db:"last_error"`
	ActorID   uint64  `json:"actor_id" db:"actor_id"`
	Attempts  uint32  `json:"attempts" db:"attempts"`
}

// TableName 指定 ImportJobEntity 对应的数据库表名。
func (ImportJobEntity) TableName() string { return "device_import" }

type importJobWithReqEntity struct {
	ImportJobEntity
	RequestJSON string `db:"request_json"`
}

func (importJobWithReqEntity) TableName() string { return "device_import" }

type deviceOwnerEntity struct {
	VendorID  *int64 `db:"vendor_id"`
	StationID *int64 `db:"station_id"`
}

func (deviceOwnerEntity) TableName() string { return "device_meta" }

// ListImports 按状态分页返回导入批次（无数据时为空切片）。
func ListImports(ctx context.Context, sqlDB *sql.DB, page paging.Page, status string, ds scope.DataScope) ([]ImportJobEntity, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	q := db.Table("device_import")
	if filter, args := ds.RestrictDevices("targets"); filter != "" {
		// 批次只在所有已登记目标都处于当前范围时可见。
		q = q.WhereRaw(`JSON_TYPE(request_json)='ARRAY' AND JSON_LENGTH(request_json)>0 AND
			(SELECT COUNT(*) FROM JSON_TABLE(
			request_json, '$[*]' COLUMNS(station_id BIGINT UNSIGNED PATH '$.station_id',
			vendor_id BIGINT UNSIGNED PATH '$.vendor_id')) AS targets
			WHERE 1=1`+filter+`) = JSON_LENGTH(request_json)`, args...)
	}
	if status != "" {
		q = q.WhereEq("status", status)
	}
	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	items, err := q.Select("import_id", "last_error", "actor_id", "attempts").
		SelectRaw("CAST(status AS CHAR) AS status").
		OrderByDesc("created_at").
		OrderByDesc("import_id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[ImportJobEntity](ctx)
	if err != nil {
		return nil, 0, err
	}
	return items, int64(total), nil
}

// InsertImportCtx 在当前上下文事务内登记导入批次（status=pending）；批次已存在时不覆盖。
// created 为 true 表示本次新建，false 表示命中既有批次（重放）。
func InsertImportCtx(ctx context.Context, importID string, actorID uint64, devices []ImportDeviceRequest) (bool, error) {
	rawDevices, err := json.Marshal(devices)
	if err != nil {
		return false, err
	}
	affected, err := db.Table("device_import").InsertOrIgnore(ctx, db.Values{
		"import_id":    importID,
		"actor_id":     actorID,
		"request_json": string(rawDevices),
		"status":       "pending",
	})
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// AcceptImportCtx 在当前上下文事务内受理导入批次并写审计。
// 重放（created=false）时锁定批次并核对发起人与设备清单，不一致返回 ImportConflict。
// 新建时锁顺序为：站点按 ID 升序 FOR SHARE → 设备身份按编号（小写）升序 FOR UPDATE，
// 随后校验站点计费方式；pricingReason 接收站点生效规则的 spec_json，返回不兼容原因，
// 空串表示兼容或无法解析（跳过）。站点不存在或未启用返回匹配 sql.ErrNoRows 的错误。
func AcceptImportCtx(
	ctx context.Context,
	actor audit.Actor,
	req ImportRequest,
	created bool,
	pricingReason func(specJSON string) string,
) error {
	if !created {
		job, stored, err := LockImportJobCtx(ctx, req.ImportID)
		if err != nil {
			return err
		}
		if job.ActorID != actor.ID || !reflect.DeepEqual(stored, req.Devices) {
			return &ImportError{Kind: ImportConflict, Message: importConflictMsg}
		}
		return nil
	}

	stations := make([]uint64, 0, len(req.Devices))
	seenSt := make(map[uint64]struct{}, len(req.Devices))
	for _, d := range req.Devices {
		if _, ok := seenSt[d.StationID]; !ok {
			seenSt[d.StationID] = struct{}{}
			stations = append(stations, d.StationID)
		}
	}
	sort.Slice(stations, func(i, j int) bool { return stations[i] < stations[j] })
	for _, st := range stations {
		if _, err := db.Table("station").
			Select("id").
			WhereEq("id", st).
			WhereNull("deleted_at").
			WhereEq("status", "active").
			SharedLock().
			First[uint64](ctx); err != nil {
			return err
		}
	}

	ordered := SortImportDevices(req.Devices)
	for _, d := range ordered {
		if err := ClaimIdentityCtx(ctx, d); err != nil {
			return err
		}
	}
	if err := checkStationImportPricingCtx(ctx, req.Devices, pricingReason); err != nil {
		return err
	}
	return audit.AppendCtx(ctx, actor, audit.Change{
		Module:    "device_import",
		Action:    "create",
		TargetID:  0,
		RequestID: req.ImportID,
		Before:    nil,
		After:     req,
	})
}

// SortImportDevices 返回按设备编号（小写）升序的副本，作为设备身份加锁顺序。
func SortImportDevices(items []ImportDeviceRequest) []ImportDeviceRequest {
	out := make([]ImportDeviceRequest, len(items))
	copy(out, items)
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].DeviceID) < strings.ToLower(out[j].DeviceID)
	})
	return out
}

// LockImportJobCtx 在当前上下文事务内 FOR UPDATE 锁定导入批次，返回批次与已登记的设备清单。
// 批次不存在时返回匹配 sql.ErrNoRows 的错误。
func LockImportJobCtx(ctx context.Context, importID string) (ImportJobEntity, []ImportDeviceRequest, error) {
	row, err := db.Table("device_import").
		Select("import_id", "last_error", "actor_id", "attempts", "request_json").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("import_id", importID).
		LockForUpdate().
		First[importJobWithReqEntity](ctx)
	if err != nil {
		return ImportJobEntity{}, nil, err
	}
	var devs []ImportDeviceRequest
	if err := json.Unmarshal([]byte(row.RequestJSON), &devs); err != nil {
		return ImportJobEntity{}, nil, err
	}
	return row.ImportJobEntity, devs, nil
}

// ClaimIdentityCtx 在当前上下文事务内占用并 FOR UPDATE 锁定设备身份：首次导入登记参数，
// 重放时要求参数完全一致，否则返回 ImportConflict。历史记录仅端口数超限时允许以新端口数修正。
func ClaimIdentityCtx(ctx context.Context, d ImportDeviceRequest) error {
	if err := d.ValidatePorts(); err != nil {
		return err
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if _, err := db.Table("device_import_identity").InsertOrIgnore(ctx, db.Values{
		"device_id":    d.DeviceID,
		"request_json": string(raw),
	}); err != nil {
		return err
	}
	storedRaw, err := db.Table("device_import_identity").
		Select("request_json").
		WhereEq("device_id", d.DeviceID).
		LockForUpdate().
		First[string](ctx)
	if err != nil {
		return err
	}
	var orig ImportDeviceRequest
	if err := json.Unmarshal([]byte(storedRaw), &orig); err != nil {
		return &ImportError{Kind: ImportConflict, Message: importConflictMsg}
	}
	if orig.ValidatePorts() != nil {
		orig.PortCount = d.PortCount
		if reflect.DeepEqual(d, orig) {
			if _, err := db.Table("device_import_identity").
				WhereEq("device_id", d.DeviceID).
				Update(ctx, db.Values{"request_json": string(raw)}); err != nil {
				return err
			}
		}
	}
	if !reflect.DeepEqual(d, orig) {
		return &ImportError{Kind: ImportConflict, Message: importConflictMsg}
	}
	return nil
}

// checkStationImportPricingCtx 对含新设备的站点读取最新生效的站点级计费规则，
// 由 pricingReason 判定兼容性，不兼容时返回 ImportPricingConflict。
func checkStationImportPricingCtx(ctx context.Context, items []ImportDeviceRequest, pricingReason func(specJSON string) string) error {
	checked := make(map[uint64]struct{}, len(items))
	for _, d := range items {
		if _, ok := checked[d.StationID]; ok {
			continue
		}
		_, err := db.Table("device_meta").
			Select("id").
			WhereEq("live_device_id", d.DeviceID).
			First[uint64](ctx)
		if err == nil {
			continue
		}
		if !db.IsNotFound(err) {
			return err
		}
		checked[d.StationID] = struct{}{}

		specRaw, err := db.Table("pricing_rule").
			Select("spec_json").
			WhereEq("station_id", d.StationID).
			WhereNull("device_id").
			WhereEq("status", "active").
			WhereNull("deleted_at").
			OrderByDesc("version").
			Limit(1).
			First[string](ctx)
		if db.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if reason := pricingReason(specRaw); reason != "" {
			return &ImportError{
				Kind:    ImportPricingConflict,
				Message: fmt.Sprintf("设备 %s 无法执行该站点的计费方式：%s，请检查所选通信协议或站点计费方式", d.DeviceID, reason),
			}
		}
	}
	return nil
}

// CompleteImportCtx 在当前上下文事务内落地 Gateway 已确认的设备档案并将批次置为 completed，写审计。
// ordered 须为 SortImportDevices 的结果；已有档案的厂商或站点不一致时返回 ImportConflict。
func CompleteImportCtx(ctx context.Context, actor audit.Actor, job ImportJobEntity, ordered []ImportDeviceRequest) error {
	for _, d := range ordered {
		owner, err := db.Table("device_meta").
			Select("vendor_id", "station_id").
			WhereEq("device_id", d.DeviceID).
			OrderByRaw("deleted_at IS NOT NULL").
			OrderBy("id").
			Limit(1).
			LockForUpdate().
			First[deviceOwnerEntity](ctx)
		if err == nil {
			if owner.VendorID == nil || uint64(*owner.VendorID) != d.VendorID || owner.StationID == nil || uint64(*owner.StationID) != d.StationID {
				return &ImportError{Kind: ImportConflict, Message: importConflictMsg}
			}
			continue
		}
		if !db.IsNotFound(err) {
			return err
		}
		if err := db.Table("device_meta").Insert(ctx, db.Values{
			"device_id":        d.DeviceID,
			"vendor_id":        d.VendorID,
			"station_id":       d.StationID,
			"model":            d.Model,
			"protocol_adapter": d.ProtocolAdapter,
			"charge_mode":      db.Raw("COALESCE(NULLIF(?, ''), DEFAULT(charge_mode))", d.ChargeMode),
		}); err != nil {
			return err
		}
	}
	if _, err := db.Table("device_import").
		WhereEq("import_id", job.ImportID).
		Update(ctx, db.Values{
			"status":     "completed",
			"last_error": nil,
			"attempts":   db.Raw("attempts + 1"),
			"retryable":  0,
		}); err != nil {
		return err
	}
	return audit.AppendCtx(ctx, actor, audit.Change{
		Module:    "device_import",
		Action:    "complete",
		TargetID:  0,
		RequestID: job.ImportID,
		Before:    nil,
		After:     map[string]any{"import_id": job.ImportID, "count": len(ordered)},
	})
}

// MarkImportFailedCtx 在当前上下文事务内将批次置为 failed、记录 lastError 并累加尝试次数。
func MarkImportFailedCtx(ctx context.Context, importID, lastError string) error {
	_, err := db.Table("device_import").
		WhereEq("import_id", importID).
		Update(ctx, db.Values{
			"status":     "failed",
			"last_error": lastError,
			"attempts":   db.Raw("attempts + 1"),
		})
	return err
}
