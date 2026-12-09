package device

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/kit/paging"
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
// VendorName、心跳、信号、端口与能力字段由接口层按 Gateway 运行态补全，库内不存储。
type AdminEntity struct {
	ID                    uint64     `json:"id"`
	DeviceID              string     `json:"device_id"`
	StationID             *uint64    `json:"station_id"`
	StationName           *string    `json:"station_name"`
	VendorID              *uint64    `json:"vendor_id"`
	VendorName            *string    `json:"vendor_name"`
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

// AdminListRequest 是管理端设备分页查询条件；StationID 为 nil、Status/Keyword 为空表示不过滤。
type AdminListRequest struct {
	Scope     scope.DataScope
	StationID *uint64
	Status    string
	Keyword   string
	Limit     uint32
	Offset    uint32
}

func scanAdmin(scanner interface {
	Scan(dest ...any) error
}) (AdminEntity, error) {
	var d AdminEntity
	var stationID, vendorID sql.NullInt64
	var stationName, model, serialNo, tagsRaw sql.NullString
	var warranty sql.NullTime
	var updatedAt time.Time
	if err := scanner.Scan(
		&d.ID, &d.DeviceID, &stationID, &vendorID, &model, &serialNo,
		&d.Status, &warranty, &tagsRaw, &updatedAt, &d.ChargeMode, &d.ProtocolAdapter, &stationName,
	); err != nil {
		return AdminEntity{}, err
	}
	if stationID.Valid && stationID.Int64 > 0 {
		v := uint64(stationID.Int64)
		d.StationID = &v
	}
	if vendorID.Valid && vendorID.Int64 > 0 {
		v := uint64(vendorID.Int64)
		d.VendorID = &v
	}
	if stationName.Valid {
		v := stationName.String
		d.StationName = &v
	}
	if model.Valid {
		v := model.String
		d.Model = &v
	}
	if serialNo.Valid {
		v := serialNo.String
		d.SerialNo = &v
	}
	if warranty.Valid {
		t := dbtime.UTCMillis(warranty.Time)
		d.WarrantyUntil = &t
	}
	d.UpdatedAt = dbtime.UTCMillis(updatedAt)
	d.Ports = []Port{}
	d.Tags = []string{}
	if tagsRaw.Valid && tagsRaw.String != "" {
		var parsed []*string
		if json.Unmarshal([]byte(tagsRaw.String), &parsed) == nil {
			for _, p := range parsed {
				if p != nil {
					d.Tags = append(d.Tags, *p)
				} else {
					d.Tags = append(d.Tags, "")
				}
			}
		}
	}
	return d, nil
}

// FindAdmin 按设备编号（live_device_id）在数据范围内读取未删除设备；
// lock 为 true 时追加 FOR UPDATE OF d，须在事务内调用。不存在或越权时返回 sql.ErrNoRows。
func FindAdmin(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, deviceID string, ds scope.DataScope, lock bool) (AdminEntity, error) {
	scFrag, scArgs := ds.RestrictDevices("d")
	query := adminDeviceFields + adminDeviceFrom + " AND d.live_device_id = ?" + scFrag
	if lock {
		query += " FOR UPDATE OF d"
	}
	args := append([]any{deviceID}, scArgs...)
	return scanAdmin(q.QueryRowContext(ctx, query, args...))
}

// ListAdmin 按数据范围、站点、状态与关键词分页查询未删除设备，按 ID 倒序。
// 返回当前页（无数据时为空切片）与过滤后的总数；运行态字段未补全。
func ListAdmin(ctx context.Context, db *sql.DB, req AdminListRequest) ([]AdminEntity, int64, error) {
	scFrag, scArgs := req.Scope.RestrictDevices("d")
	where := scFrag
	args := slices.Clone(scArgs)
	if req.StationID != nil {
		where += " AND d.station_id = ?"
		args = append(args, *req.StationID)
	}
	if req.Status != "" {
		where += " AND d.status = ?"
		args = append(args, req.Status)
	}
	if req.Keyword != "" {
		pat := paging.LikePattern(req.Keyword)
		where += " AND (d.device_id LIKE ? ESCAPE '!' OR d.model LIKE ? ESCAPE '!' OR s.name LIKE ? ESCAPE '!')"
		args = append(args, pat, pat, pat)
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+adminDeviceFrom+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(
		ctx,
		adminDeviceFields+adminDeviceFrom+where+" ORDER BY d.id DESC LIMIT ? OFFSET ?",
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

// UpdateAdminStatus 在调用方事务内更新设备运营状态与 updated_at（UTC 毫秒）；
// 调用方须已用 FindAdmin(lock=true) 锁定该行。
func UpdateAdminStatus(ctx context.Context, tx *sql.Tx, id uint64, status string, updatedAt time.Time) error {
	_, err := tx.ExecContext(
		ctx,
		"UPDATE device_meta SET status = ?, updated_at = ? WHERE id = ?",
		status, dbtime.FormatMySQLParam(updatedAt), id,
	)
	return err
}

// UpdateAdminProfile 在调用方事务内覆盖设备资料；model、serialNo、warranty 为 nil 时写入 NULL，
// tags 以 JSON 数组存储。调用方须已用 FindAdmin(lock=true) 锁定该行。
func UpdateAdminProfile(
	ctx context.Context,
	tx *sql.Tx,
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
	_, err = tx.ExecContext(
		ctx,
		"UPDATE device_meta SET model = ?, serial_no = ?, warranty_until = ?, tags_json = ?, updated_at = ? WHERE id = ?",
		model, serialNo, wParam, string(tagsJSON), dbtime.FormatMySQLParam(updatedAt), id,
	)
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
	ImportID  string  `json:"import_id"`
	Status    string  `json:"status"`
	LastError *string `json:"last_error"`
	ActorID   uint64  `json:"actor_id"`
	Attempts  uint32  `json:"attempts"`
}

// ListImports 按状态分页返回导入批次（无数据时为空切片）。
func ListImports(ctx context.Context, db *sql.DB, page paging.Page, status string) ([]ImportJobEntity, int64, error) {
	fromWhere := " FROM device_import WHERE 1=1"
	var args []any
	if status != "" {
		fromWhere += " AND status = ?"
		args = append(args, status)
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+fromWhere, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	rows, err := db.QueryContext(
		ctx,
		"SELECT import_id, CAST(status AS CHAR) AS status, last_error, actor_id, attempts"+fromWhere+" ORDER BY created_at DESC, import_id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), page.Size, page.Offset())...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]ImportJobEntity, 0)
	for rows.Next() {
		var j ImportJobEntity
		var lastErr sql.NullString
		if err := rows.Scan(&j.ImportID, &j.Status, &lastErr, &j.ActorID, &j.Attempts); err != nil {
			return nil, 0, err
		}
		if lastErr.Valid {
			v := lastErr.String
			j.LastError = &v
		}
		items = append(items, j)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// InsertImport 在调用方事务内登记导入批次（status=pending）；批次已存在时不覆盖。
// created 为 true 表示本次新建，false 表示命中既有批次（重放）。
func InsertImport(ctx context.Context, tx *sql.Tx, importID string, actorID uint64, devices []ImportDeviceRequest) (bool, error) {
	rawDevices, err := json.Marshal(devices)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(
		ctx,
		"INSERT INTO device_import (import_id, actor_id, request_json, status) VALUES (?, ?, ?, 'pending') ON DUPLICATE KEY UPDATE import_id = import_id",
		importID, actorID, string(rawDevices),
	)
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	return affected == 1, nil
}

// AcceptImport 在调用方事务内受理导入批次并写审计。
// 重放（created=false）时锁定批次并核对发起人与设备清单，不一致返回 ImportConflict。
// 新建时锁顺序为：站点按 ID 升序 FOR SHARE → 设备身份按编号（小写）升序 FOR UPDATE，
// 随后校验站点计费方式；pricingReason 接收站点生效规则的 spec_json，返回不兼容原因，
// 空串表示兼容或无法解析（跳过）。站点不存在或未启用返回 sql.ErrNoRows。
func AcceptImport(
	ctx context.Context,
	tx *sql.Tx,
	actor audit.Actor,
	req ImportRequest,
	created bool,
	pricingReason func(specJSON string) string,
) error {
	if !created {
		_, stored, err := LockImportJob(ctx, tx, req.ImportID)
		if err != nil {
			return err
		}
		var owner uint64
		if err := tx.QueryRowContext(ctx, "SELECT actor_id FROM device_import WHERE import_id = ?", req.ImportID).Scan(&owner); err != nil {
			return err
		}
		if owner != actor.ID || !reflect.DeepEqual(stored, req.Devices) {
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
		var hit uint64
		if err := tx.QueryRowContext(ctx, "SELECT id FROM station WHERE id = ? AND deleted_at IS NULL AND status = 'active' FOR SHARE", st).Scan(&hit); err != nil {
			return err
		}
	}

	ordered := SortImportDevices(req.Devices)
	for _, d := range ordered {
		if err := ClaimIdentity(ctx, tx, d); err != nil {
			return err
		}
	}
	if err := checkStationImportPricing(ctx, tx, req.Devices, pricingReason); err != nil {
		return err
	}
	return audit.Append(ctx, tx, actor, audit.Change{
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

// LockImportJob 在调用方事务内 FOR UPDATE 锁定导入批次，返回批次与已登记的设备清单。
// 批次不存在时返回 sql.ErrNoRows。
func LockImportJob(ctx context.Context, tx *sql.Tx, importID string) (ImportJobEntity, []ImportDeviceRequest, error) {
	var j ImportJobEntity
	var lastErr sql.NullString
	var rawReq string
	if err := tx.QueryRowContext(
		ctx,
		"SELECT import_id, CAST(status AS CHAR) AS status, last_error, actor_id, attempts, request_json FROM device_import WHERE import_id = ? FOR UPDATE",
		importID,
	).Scan(&j.ImportID, &j.Status, &lastErr, &j.ActorID, &j.Attempts, &rawReq); err != nil {
		return ImportJobEntity{}, nil, err
	}
	if lastErr.Valid {
		v := lastErr.String
		j.LastError = &v
	}
	var devs []ImportDeviceRequest
	if err := json.Unmarshal([]byte(rawReq), &devs); err != nil {
		return ImportJobEntity{}, nil, err
	}
	return j, devs, nil
}

// ClaimIdentity 在调用方事务内占用并 FOR UPDATE 锁定设备身份：首次导入登记参数，
// 重放时要求参数完全一致，否则返回 ImportConflict。历史记录仅端口数超限时允许以新端口数修正。
func ClaimIdentity(ctx context.Context, tx *sql.Tx, d ImportDeviceRequest) error {
	if err := d.ValidatePorts(); err != nil {
		return err
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO device_import_identity (device_id, request_json) VALUES (?, ?) ON DUPLICATE KEY UPDATE device_id = device_id",
		d.DeviceID, string(raw),
	); err != nil {
		return err
	}
	var storedRaw string
	if err := tx.QueryRowContext(
		ctx,
		"SELECT request_json FROM device_import_identity WHERE device_id = ? FOR UPDATE",
		d.DeviceID,
	).Scan(&storedRaw); err != nil {
		return err
	}
	var orig ImportDeviceRequest
	if err := json.Unmarshal([]byte(storedRaw), &orig); err != nil {
		return &ImportError{Kind: ImportConflict, Message: importConflictMsg}
	}
	if orig.ValidatePorts() != nil {
		orig.PortCount = d.PortCount
		if reflect.DeepEqual(d, orig) {
			if _, err := tx.ExecContext(ctx, "UPDATE device_import_identity SET request_json = ? WHERE device_id = ?", string(raw), d.DeviceID); err != nil {
				return err
			}
		}
	}
	if !reflect.DeepEqual(d, orig) {
		return &ImportError{Kind: ImportConflict, Message: importConflictMsg}
	}
	return nil
}

// checkStationImportPricing 对含新设备的站点读取最新生效的站点级计费规则，
// 由 pricingReason 判定兼容性，不兼容时返回 ImportPricingConflict。
func checkStationImportPricing(ctx context.Context, tx *sql.Tx, items []ImportDeviceRequest, pricingReason func(specJSON string) string) error {
	checked := make(map[uint64]struct{}, len(items))
	for _, d := range items {
		if _, ok := checked[d.StationID]; ok {
			continue
		}
		var existing uint64
		err := tx.QueryRowContext(ctx, "SELECT id FROM device_meta WHERE live_device_id = ?", d.DeviceID).Scan(&existing)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		checked[d.StationID] = struct{}{}

		var specRaw string
		err = tx.QueryRowContext(
			ctx,
			"SELECT spec_json FROM pricing_rule WHERE station_id = ? AND device_id IS NULL AND status = 'active' AND deleted_at IS NULL ORDER BY version DESC LIMIT 1",
			d.StationID,
		).Scan(&specRaw)
		if errors.Is(err, sql.ErrNoRows) {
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

// CompleteImport 在调用方事务内落地 Gateway 已确认的设备档案并将批次置为 completed，写审计。
// ordered 须为 SortImportDevices 的结果；已有档案的厂商或站点不一致时返回 ImportConflict。
func CompleteImport(ctx context.Context, tx *sql.Tx, actor audit.Actor, job ImportJobEntity, ordered []ImportDeviceRequest) error {
	for _, d := range ordered {
		var vendorID, stationID sql.NullInt64
		err := tx.QueryRowContext(
			ctx,
			"SELECT vendor_id, station_id FROM device_meta WHERE device_id = ? ORDER BY deleted_at IS NOT NULL, id LIMIT 1 FOR UPDATE",
			d.DeviceID,
		).Scan(&vendorID, &stationID)
		if err == nil {
			if !vendorID.Valid || uint64(vendorID.Int64) != d.VendorID || !stationID.Valid || uint64(stationID.Int64) != d.StationID {
				return &ImportError{Kind: ImportConflict, Message: importConflictMsg}
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			"INSERT INTO device_meta (device_id, vendor_id, station_id, model, protocol_adapter, charge_mode) VALUES (?, ?, ?, ?, ?, COALESCE(NULLIF(?, ''), DEFAULT(charge_mode)))",
			d.DeviceID, d.VendorID, d.StationID, d.Model, d.ProtocolAdapter, d.ChargeMode,
		); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE device_import SET status = 'completed', last_error = NULL, attempts = attempts + 1, retryable = 0 WHERE import_id = ?",
		job.ImportID,
	); err != nil {
		return err
	}
	return audit.Append(ctx, tx, actor, audit.Change{
		Module:    "device_import",
		Action:    "complete",
		TargetID:  0,
		RequestID: job.ImportID,
		Before:    nil,
		After:     map[string]any{"import_id": job.ImportID, "count": len(ordered)},
	})
}

// MarkImportFailed 在调用方事务内将批次置为 failed、记录 lastError 并累加尝试次数。
func MarkImportFailed(ctx context.Context, tx *sql.Tx, importID, lastError string) error {
	_, err := tx.ExecContext(
		ctx,
		"UPDATE device_import SET status = 'failed', last_error = ?, attempts = attempts + 1 WHERE import_id = ?",
		lastError, importID,
	)
	return err
}
