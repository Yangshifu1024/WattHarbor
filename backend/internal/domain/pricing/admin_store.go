package pricing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/platform/mysql"
)

// 本文件承载管理端资费方案（模板、发布、继承）的表访问与事务用例；纯计算规则仍在包内其他文件。

const activeRuleSQL = `status = 'active' AND deleted_at IS NULL
 AND (effective_from IS NULL OR effective_from <= UTC_TIMESTAMP(3))
 AND (effective_to IS NULL OR effective_to > UTC_TIMESTAMP(3))`

// ErrAdminDataUnavailable 表示数据暂不可读或快照无法解析，接口层映射为 503/5003。
var ErrAdminDataUnavailable = errors.New("pricing: 资费数据暂时无法读取或保存")

// AdminConflictError 表示版本、状态或幂等凭据冲突，接口层映射为 409/2009；
// Suffix 为追加在通用冲突文案之后的明细（含前导分隔符，可为空）。
type AdminConflictError struct {
	Suffix string
}

func (e *AdminConflictError) Error() string { return "pricing: 状态冲突" + e.Suffix }

// AdminForbiddenError 表示站点或厂商超出管理员数据范围，接口层映射为 403/1003，Message 直接展示。
type AdminForbiddenError struct {
	Message string
}

func (e *AdminForbiddenError) Error() string { return e.Message }

// AdminProfileLockError 包装事务内锁定操作者资料（identity.LockManagementProfile）的失败，
// 便于接口层沿用锁定资料专用的错误映射。
type AdminProfileLockError struct {
	Err error
}

func (e *AdminProfileLockError) Error() string { return e.Err.Error() }

func (e *AdminProfileLockError) Unwrap() error { return e.Err }

// AdminOperatorRequest 描述发起写操作的管理员：已认证资料、所需权限、客户端 IP 与请求 ID（用于审计）。
type AdminOperatorRequest struct {
	Profile   *identity.AdminProfile
	Perm      rbac.Permission
	ClientIP  string
	RequestID string
}

// AdminTemplateReply 为资费模板列表元素，Scheme 解析自 spec_json。
type AdminTemplateReply struct {
	ID      uint64 `json:"id"`
	Version uint32 `json:"version"`
	Status  string `json:"status"`
	Scheme  Scheme `json:"scheme"`
}

// AdminTemplateSaveRequest 为新建或修改模板的请求体。
type AdminTemplateSaveRequest struct {
	Scheme          Scheme `json:"scheme"`
	ExpectedVersion uint32 `json:"expected_version"`
}

// AdminTemplateStatusRequest 为修改模板状态或删除模板的请求体。
type AdminTemplateStatusRequest struct {
	ExpectedVersion uint32 `json:"expected_version"`
	Status          string `json:"status"`
}

// AdminPublicationRequest 为向站点/设备发布资费方案的请求体；其规范 JSON 的 SHA-256 作为幂等载荷摘要。
type AdminPublicationRequest struct {
	RequestID       string  `json:"request_id"`
	StationID       uint64  `json:"station_id"`
	DeviceID        string  `json:"device_id"`
	TemplateID      uint64  `json:"template_id"`
	TemplateVersion uint32  `json:"template_version"`
	ExpectedVersion uint32  `json:"expected_version"`
	Scheme          *Scheme `json:"scheme,omitempty"`
}

// AdminPublicationReply 为发布结果；Replayed 表示命中同一请求编号的既有发布。
type AdminPublicationReply struct {
	ID       uint64 `json:"id"`
	Version  uint32 `json:"version"`
	Replayed bool   `json:"replayed"`
}

// AdminInheritanceRequest 为设备恢复继承整站默认方案的请求体。
type AdminInheritanceRequest struct {
	DeviceID        string `json:"device_id"`
	ExpectedVersion uint32 `json:"expected_version"`
}

// ListAdminTemplates 按 ID 倒序返回未删除的资费模板；spec_json 无法解析或缺少 scheme 的行被跳过。
func ListAdminTemplates(ctx context.Context, db *sql.DB) ([]AdminTemplateReply, error) {
	rows, err := db.QueryContext(
		ctx,
		"SELECT id, version, CAST(status AS CHAR) AS status, spec_json FROM pricing_template WHERE deleted_at IS NULL ORDER BY id DESC",
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]AdminTemplateReply, 0)
	for rows.Next() {
		var id uint64
		var ver uint32
		var status, specRaw string
		if err := rows.Scan(&id, &ver, &status, &specRaw); err != nil {
			return nil, err
		}
		var env struct {
			Scheme *Scheme `json:"scheme"`
		}
		if json.Unmarshal([]byte(specRaw), &env) != nil || env.Scheme == nil {
			continue
		}
		items = append(items, AdminTemplateReply{
			ID:      id,
			Version: ver,
			Status:  status,
			Scheme:  *env.Scheme,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// adminTemplateTx 为模板写事务的公共前置结果。
type adminTemplateTx struct {
	tx      *sql.Tx
	actor   audit.Actor
	before  any
	nextVer uint32
}

// beginAdminTemplateTx 以 READ COMMITTED 开启事务，先锁操作者资料，再按需 `FOR UPDATE` 锁定目标模板并核对版本。
// targetID 为 0 表示新建，此时变更前快照为空模板、下一版本为 1。调用方负责回滚。
func beginAdminTemplateTx(ctx context.Context, db *sql.DB, op AdminOperatorRequest, targetID uint64, expected uint32) (*adminTemplateTx, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return nil, err
	}
	out := &adminTemplateTx{tx: tx, nextVer: 1}
	current, err := identity.LockManagementProfile(ctx, tx, op.Profile, op.Perm)
	if err != nil {
		return out, &AdminProfileLockError{Err: err}
	}
	out.actor = audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: op.ClientIP,
	}
	if targetID == 0 {
		out.before = map[string]any{
			"ID": 0, "Name": "", "Remark": "", "SpecJSON": nil, "DisplayJSON": nil, "Status": "", "Version": 0,
		}
		return out, nil
	}
	out.before, out.nextVer, err = lockTemplateForUpdate(ctx, tx, targetID, expected)
	return out, err
}

func lockTemplateForUpdate(ctx context.Context, tx *sql.Tx, id uint64, expected uint32) (map[string]any, uint32, error) {
	var name, remark, specRaw, dispRaw, status string
	var ver uint32
	if err := tx.QueryRowContext(
		ctx,
		`SELECT name, remark, CAST(spec_json AS CHAR), CAST(display_json AS CHAR),
		 CAST(status AS CHAR), version FROM pricing_template WHERE id = ? AND deleted_at IS NULL FOR UPDATE`,
		id,
	).Scan(&name, &remark, &specRaw, &dispRaw, &status, &ver); err != nil {
		return nil, 0, err
	}
	if ver != expected {
		return nil, 0, &AdminConflictError{}
	}
	next := ver + 1
	if next < ver {
		return nil, 0, &AdminConflictError{}
	}
	return map[string]any{
		"ID":          id,
		"Name":        name,
		"Remark":      remark,
		"SpecJSON":    base64.StdEncoding.EncodeToString([]byte(specRaw)),
		"DisplayJSON": base64.StdEncoding.EncodeToString([]byte(dispRaw)),
		"Status":      status,
		"Version":     ver,
	}, next, nil
}

// SaveAdminTemplate 在单个事务内新建（targetID 为 0）或修改资费模板并写审计，返回模板 ID 与新版本。
// 调用方须已规范化并校验 in.Scheme；版本不符或方案无法生成快照时返回 *AdminConflictError，
// 目标模板不存在时返回 sql.ErrNoRows，锁定操作者失败时返回 *AdminProfileLockError。
func SaveAdminTemplate(ctx context.Context, db *sql.DB, op AdminOperatorRequest, targetID uint64, in AdminTemplateSaveRequest) (uint64, uint32, error) {
	st, err := beginAdminTemplateTx(ctx, db, op, targetID, in.ExpectedVersion)
	if st != nil {
		defer func() { _ = st.tx.Rollback() }()
	}
	if err != nil {
		return 0, 0, err
	}
	tx := st.tx
	spec, err := FirstPackageSpec(&in.Scheme)
	if err != nil {
		return 0, 0, &AdminConflictError{}
	}
	dispRaw, err := json.Marshal(in.Scheme.Display)
	if err != nil {
		return 0, 0, err
	}
	if targetID == 0 {
		res, err := tx.ExecContext(
			ctx,
			"INSERT INTO pricing_template (name, remark, spec_json, display_json, version) VALUES (?, ?, ?, ?, ?)",
			in.Scheme.Name, in.Scheme.Remark, spec, string(dispRaw), st.nextVer,
		)
		if err != nil {
			return 0, 0, err
		}
		lastID, err := res.LastInsertId()
		if err != nil {
			return 0, 0, err
		}
		targetID = uint64(lastID)
	} else {
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE pricing_template SET name = ?, remark = ?, spec_json = ?, display_json = ?, version = ? WHERE id = ?",
			in.Scheme.Name, in.Scheme.Remark, spec, string(dispRaw), st.nextVer, targetID,
		); err != nil {
			return 0, 0, err
		}
	}
	if err := audit.Append(ctx, tx, st.actor, audit.Change{
		Module:    "pricing_template",
		Action:    "charging_scheme.save",
		TargetID:  targetID,
		RequestID: op.RequestID,
		Before:    st.before,
		After:     in.Scheme,
	}); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return targetID, st.nextVer, nil
}

// ChangeAdminTemplateStatus 在单个事务内修改模板状态并写审计；remove 为 true 时置为 disabled 并软删除。
// 错误语义同 SaveAdminTemplate。
func ChangeAdminTemplateStatus(ctx context.Context, db *sql.DB, op AdminOperatorRequest, targetID uint64, in AdminTemplateStatusRequest, remove bool) error {
	st, err := beginAdminTemplateTx(ctx, db, op, targetID, in.ExpectedVersion)
	if st != nil {
		defer func() { _ = st.tx.Rollback() }()
	}
	if err != nil {
		return err
	}
	tx := st.tx
	nextStatus := in.Status
	if remove {
		nextStatus = "disabled"
	}
	if _, err := tx.ExecContext(
		ctx,
		"UPDATE pricing_template SET status = ?, version = ?, deleted_at = IF(?, UTC_TIMESTAMP(3), deleted_at) WHERE id = ?",
		nextStatus, st.nextVer, remove, targetID,
	); err != nil {
		return err
	}
	if err := audit.Append(ctx, tx, st.actor, audit.Change{
		Module:    "pricing_template",
		Action:    "charging_scheme.status",
		TargetID:  targetID,
		RequestID: op.RequestID,
		Before:    st.before,
		After:     in,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// lockAdminStationTarget 按固定锁序校验发布目标：锁操作者资料 → 非锁定读范围并校验 →
// `FOR UPDATE` 锁站点 → `FOR SHARE` 锁范围并复核，防止并发授权漂移。返回锁定后的操作者资料。
func lockAdminStationTarget(ctx context.Context, tx *sql.Tx, op AdminOperatorRequest, stationID uint64, deviceID string) (*identity.AdminProfile, error) {
	current, err := identity.LockManagementProfile(ctx, tx, op.Profile, op.Perm)
	if err != nil {
		return nil, &AdminProfileLockError{Err: err}
	}
	dsRead, err := scope.Read(ctx, tx, current.ID)
	if err != nil {
		return nil, err
	}
	if _, err := RequireAdminTarget(ctx, tx, dsRead, stationID, deviceID); err != nil {
		return nil, err
	}
	var lockedStation uint64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM station WHERE id = ? AND deleted_at IS NULL FOR UPDATE", stationID).Scan(&lockedStation); err != nil {
		return nil, err
	}
	dsLocked, err := scope.Lock(ctx, tx, current.ID)
	if err != nil {
		return nil, err
	}
	if _, err := RequireAdminTarget(ctx, tx, dsLocked, stationID, deviceID); err != nil {
		return nil, err
	}
	return current, nil
}

// PublishAdminRule 在 READ COMMITTED 事务内向站点（DeviceID 为空）或设备发布资费方案：
// 校验数据范围并锁站点，按 request_id 幂等（同操作者同载荷摘要时提交并返回 Replayed），
// 读取模板快照（FOR SHARE）或使用内联方案，核对设备协议能力与期望版本，停用旧的生效规则，
// 写入 pricing_rule、pricing_publication 与审计。调用方须已校验请求格式。
// 冲突返回 *AdminConflictError，范围越权返回 *AdminForbiddenError，记录缺失返回 sql.ErrNoRows，
// 快照不可用返回 ErrAdminDataUnavailable，锁定操作者失败返回 *AdminProfileLockError。
func PublishAdminRule(ctx context.Context, db *sql.DB, op AdminOperatorRequest, in AdminPublicationRequest) (AdminPublicationReply, error) {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return AdminPublicationReply{}, err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := lockAdminStationTarget(ctx, tx, op, in.StationID, in.DeviceID)
	if err != nil {
		return AdminPublicationReply{}, err
	}

	canonical, err := GoJSON(in)
	if err != nil {
		return AdminPublicationReply{}, ErrAdminDataUnavailable
	}
	sum := sha256.Sum256([]byte(canonical))
	hashHex := hex.EncodeToString(sum[:])

	var priorActor, priorRule uint64
	var priorHash string
	var priorVer uint32
	err = tx.QueryRowContext(
		ctx,
		"SELECT actor_id, payload_hash, rule_id, version FROM pricing_publication WHERE request_id = ?",
		in.RequestID,
	).Scan(&priorActor, &priorHash, &priorRule, &priorVer)
	if err == nil {
		if priorActor != current.ID || priorHash != hashHex {
			return AdminPublicationReply{}, &AdminConflictError{}
		}
		if err := tx.Commit(); err != nil {
			return AdminPublicationReply{}, err
		}
		return AdminPublicationReply{ID: priorRule, Version: priorVer, Replayed: true}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AdminPublicationReply{}, err
	}

	var scheme Scheme
	if in.Scheme != nil {
		scheme = *in.Scheme
	} else {
		var tplVer uint32
		var specRaw string
		if err := tx.QueryRowContext(
			ctx,
			"SELECT version, spec_json FROM pricing_template WHERE id = ? AND status = 'active' AND deleted_at IS NULL FOR SHARE",
			in.TemplateID,
		).Scan(&tplVer, &specRaw); err != nil {
			return AdminPublicationReply{}, err
		}
		if tplVer != in.TemplateVersion {
			return AdminPublicationReply{}, &AdminConflictError{}
		}
		var env struct {
			Scheme *Scheme `json:"scheme"`
		}
		if json.Unmarshal([]byte(specRaw), &env) != nil || env.Scheme == nil {
			return AdminPublicationReply{}, ErrAdminDataUnavailable
		}
		scheme = *env.Scheme
	}
	scheme.Normalize()
	if err := scheme.ValidateInput(); err != nil {
		return AdminPublicationReply{}, &AdminConflictError{Suffix: ": " + err.Error()}
	}
	if err := checkStationRuleAdapters(ctx, tx, in.StationID, in.DeviceID); err != nil {
		return AdminPublicationReply{}, err
	}
	ver, err := LatestRuleVersion(ctx, tx, in.StationID, in.DeviceID)
	if err != nil {
		return AdminPublicationReply{}, err
	}
	if ver != in.ExpectedVersion {
		return AdminPublicationReply{}, &AdminConflictError{}
	}
	nextVer := ver + 1
	if nextVer < ver {
		return AdminPublicationReply{}, &AdminConflictError{}
	}
	snapshot, err := FirstPackageSpec(&scheme)
	if err != nil {
		return AdminPublicationReply{}, ErrAdminDataUnavailable
	}
	if err := disableActivePricingRules(ctx, tx, in.StationID, in.DeviceID); err != nil {
		return AdminPublicationReply{}, err
	}

	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO pricing_rule (name, station_id, device_id, template_id, spec_json, channel, version, status)
		 VALUES (?, ?, NULLIF(?, ''), NULLIF(?, 0), ?, 'default', ?, 'active')`,
		scheme.Name, in.StationID, in.DeviceID, in.TemplateID, snapshot, nextVer,
	)
	if err != nil {
		return AdminPublicationReply{}, err
	}
	ruleID, err := res.LastInsertId()
	if err != nil {
		return AdminPublicationReply{}, err
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO pricing_publication (request_id, actor_id, payload_hash, rule_id, version) VALUES (?, ?, ?, ?, ?)",
		in.RequestID, current.ID, hashHex, ruleID, nextVer,
	); err != nil {
		if mysql.IsUniqueViolation(err) {
			return AdminPublicationReply{}, &AdminConflictError{}
		}
		return AdminPublicationReply{}, err
	}
	if err := audit.Append(ctx, tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: op.ClientIP,
	}, audit.Change{
		Module:    "pricing_rule",
		Action:    "charging_scheme.apply",
		TargetID:  uint64(ruleID),
		RequestID: op.RequestID,
		Before:    nil,
		After: map[string]any{
			"name":        scheme.Name,
			"station_id":  in.StationID,
			"device_id":   in.DeviceID,
			"template_id": in.TemplateID,
			"spec_json":   snapshot,
			"channel":     "default",
			"version":     nextVer,
			"status":      "active",
		},
	}); err != nil {
		return AdminPublicationReply{}, err
	}
	if err := tx.Commit(); err != nil {
		return AdminPublicationReply{}, err
	}
	return AdminPublicationReply{ID: uint64(ruleID), Version: nextVer, Replayed: false}, nil
}

// InheritAdminStationRule 在 READ COMMITTED 事务内停用设备的专属生效规则，使其继承整站默认方案并写审计。
// 锁序同 PublishAdminRule；整站默认规则缺失或无效时返回 ErrAdminDataUnavailable，其余错误语义同 PublishAdminRule。
func InheritAdminStationRule(ctx context.Context, db *sql.DB, op AdminOperatorRequest, stationID uint64, in AdminInheritanceRequest) error {
	tx, err := mysql.BeginReadCommitted(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	current, err := lockAdminStationTarget(ctx, tx, op, stationID, in.DeviceID)
	if err != nil {
		return err
	}
	if _, err := LoadActiveRule(ctx, tx, stationID, ""); err != nil {
		if errors.Is(err, ErrActiveRuleMissing) || errors.Is(err, ErrActiveRuleInvalid) {
			return ErrAdminDataUnavailable
		}
		return err
	}
	if err := checkStationRuleAdapters(ctx, tx, stationID, in.DeviceID); err != nil {
		return err
	}
	ver, err := LatestRuleVersion(ctx, tx, stationID, in.DeviceID)
	if err != nil {
		return err
	}
	if ver != in.ExpectedVersion {
		return &AdminConflictError{}
	}
	if err := disableActivePricingRules(ctx, tx, stationID, in.DeviceID); err != nil {
		return err
	}
	if err := audit.Append(ctx, tx, audit.Actor{
		ID:       current.ID,
		Username: current.Username,
		ClientIP: op.ClientIP,
	}, audit.Change{
		Module:    "station",
		Action:    "charging_scheme.inherit",
		TargetID:  stationID,
		RequestID: op.RequestID,
		Before:    nil,
		After:     in,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// RequireAdminTarget 校验站点/设备是否在管理员数据范围内，返回设备的协议适配器（整站或设备档案缺失时为空串）。
// 厂商范围受限时不允许整站操作，且设备档案缺失返回 sql.ErrNoRows；越权返回 *AdminForbiddenError。
func RequireAdminTarget(ctx context.Context, q SQLQueryable, ds scope.DataScope, stationID uint64, deviceID string) (string, error) {
	if !ds.AllowsStation(stationID) {
		return "", &AdminForbiddenError{Message: "该站点不在您的数据范围内"}
	}
	if deviceID == "" {
		if len(ds.VendorIDs()) == 0 {
			return "", nil
		}
		return "", &AdminForbiddenError{Message: "厂商数据范围受限，不能修改整站默认配置"}
	}
	var vendorID sql.NullInt64
	var adapter string
	err := q.QueryRowContext(
		ctx,
		"SELECT vendor_id, protocol_adapter FROM device_meta WHERE station_id = ? AND live_device_id = ?",
		stationID, deviceID,
	).Scan(&vendorID, &adapter)
	if errors.Is(err, sql.ErrNoRows) {
		if len(ds.VendorIDs()) > 0 {
			return "", sql.ErrNoRows
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(ds.VendorIDs()) > 0 {
		if !vendorID.Valid || !ds.AllowsVendor(uint64(vendorID.Int64)) {
			return "", &AdminForbiddenError{Message: "该设备厂商不在您的数据范围内"}
		}
	}
	return adapter, nil
}

// LatestRuleVersion 返回站点默认（deviceID 为空）或设备专属规则的最大版本号，含已停用规则；无记录时为 0。
func LatestRuleVersion(ctx context.Context, q SQLQueryable, stationID uint64, deviceID string) (uint32, error) {
	var ver uint32
	err := q.QueryRowContext(
		ctx,
		"SELECT version FROM pricing_rule WHERE station_id = ? AND device_id <=> NULLIF(?, '') ORDER BY version DESC, id DESC LIMIT 1",
		stationID, deviceID,
	).Scan(&ver)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return ver, err
}

// disableActivePricingRules 按 ID 升序逐行停用目标的生效规则，保持稳定锁序。
func disableActivePricingRules(ctx context.Context, tx *sql.Tx, stationID uint64, deviceID string) error {
	var ids []uint64
	if err := func() error {
		rows, err := tx.QueryContext(
			ctx,
			"SELECT id FROM pricing_rule WHERE station_id = ? AND device_id <=> NULLIF(?, '') AND status = 'active' ORDER BY id",
			stationID, deviceID,
		)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id uint64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	}(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE pricing_rule SET status = 'disabled' WHERE id = ? AND status = 'active'", id); err != nil {
			return err
		}
	}
	return nil
}

// checkStationRuleAdapters 以 `FOR SHARE` 锁定受影响设备档案并核对其协议支持资费下发：
// 整站发布覆盖未被设备专属生效规则覆盖的设备，设备发布只校验该设备（缺失即冲突）。
func checkStationRuleAdapters(ctx context.Context, tx *sql.Tx, stationID uint64, deviceID string) error {
	query := "SELECT d.device_id, d.protocol_adapter FROM device_meta d WHERE d.deleted_at IS NULL AND d.station_id = ?"
	args := []any{stationID}
	if deviceID == "" {
		query += " AND d.device_id NOT IN (SELECT device_id FROM pricing_rule WHERE station_id = ? AND device_id IS NOT NULL AND " + activeRuleSQL + ")"
		args = append(args, stationID)
	} else {
		query += " AND d.live_device_id = ?"
		args = append(args, deviceID)
	}
	query += " ORDER BY d.id FOR SHARE OF d"
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	type devAdapterEntity struct {
		id      string
		adapter string
	}
	var list []devAdapterEntity
	for rows.Next() {
		var item devAdapterEntity
		if err := rows.Scan(&item.id, &item.adapter); err != nil {
			return err
		}
		list = append(list, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if deviceID != "" && len(list) == 0 {
		return &AdminConflictError{Suffix: ": record not found"}
	}
	for _, item := range list {
		if _, err := ProtocolCapabilitiesForAdapter(item.adapter); err != nil {
			return &AdminConflictError{Suffix: fmt.Sprintf(": 设备%s：%s", item.id, err.Error())}
		}
	}
	return nil
}
