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
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
)

// 本文件承载管理端资费方案（模板、发布、继承）的表访问与事务用例；纯计算规则仍在包内其他文件。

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

type pricingTemplateListEntity struct {
	ID       uint64 `db:"id"`
	Version  uint32 `db:"version"`
	Status   string `db:"status"`
	SpecJSON string `db:"spec_json"`
}

// TableName 指定 pricingTemplateListEntity 对应的数据库表名。
func (pricingTemplateListEntity) TableName() string { return "pricing_template" }

type pricingTemplateLockedEntity struct {
	Name        string `db:"name"`
	Remark      string `db:"remark"`
	SpecJSON    string `db:"spec_json"`
	DisplayJSON string `db:"display_json"`
	Status      string `db:"status"`
	Version     uint32 `db:"version"`
}

// TableName 指定 pricingTemplateLockedEntity 对应的数据库表名。
func (pricingTemplateLockedEntity) TableName() string { return "pricing_template" }

type pricingPublicationEntity struct {
	ActorID     uint64 `db:"actor_id"`
	PayloadHash string `db:"payload_hash"`
	RuleID      uint64 `db:"rule_id"`
	Version     uint32 `db:"version"`
}

// TableName 指定 pricingPublicationEntity 对应的数据库表名。
func (pricingPublicationEntity) TableName() string { return "pricing_publication" }

type pricingTemplateSpecEntity struct {
	Version  uint32 `db:"version"`
	SpecJSON string `db:"spec_json"`
}

// TableName 指定 pricingTemplateSpecEntity 对应的数据库表名。
func (pricingTemplateSpecEntity) TableName() string { return "pricing_template" }

type devAdapterEntity struct {
	ID      string `db:"device_id"`
	Adapter string `db:"protocol_adapter"`
}

// TableName 指定 devAdapterEntity 对应的数据库表名。
func (devAdapterEntity) TableName() string { return "device_meta" }

// ListAdminTemplates 按 ID 倒序返回未删除的资费模板；spec_json 无法解析或缺少 scheme 的行被跳过。
func ListAdminTemplates(ctx context.Context, sqlDB *sql.DB) ([]AdminTemplateReply, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	rows, err := db.Table("pricing_template").
		SelectRaw("id, version, CAST(status AS CHAR) AS status, spec_json").
		WhereNull("deleted_at").
		OrderByDesc("id").
		Get[pricingTemplateListEntity](ctx)
	if err != nil {
		return nil, err
	}

	items := make([]AdminTemplateReply, 0, len(rows))
	for _, row := range rows {
		var env struct {
			Scheme *Scheme `json:"scheme"`
		}
		if json.Unmarshal([]byte(row.SpecJSON), &env) != nil || env.Scheme == nil {
			continue
		}
		items = append(items, AdminTemplateReply{
			ID:      row.ID,
			Version: row.Version,
			Status:  row.Status,
			Scheme:  *env.Scheme,
		})
	}
	return items, nil
}

// adminTemplateTxEntity 为模板写事务的公共前置结果。
type adminTemplateTxEntity struct {
	actor   audit.Actor
	before  any
	nextVer uint32
}

// beginAdminTemplateTxCtx 在 Laravel 事务上下文内先锁操作者资料，再按需 `FOR UPDATE` 锁定目标模板并核对版本。
// targetID 为 0 表示新建，此时变更前快照为空模板、下一版本为 1。
func beginAdminTemplateTxCtx(ctx context.Context, op AdminOperatorRequest, targetID uint64, expected uint32) (*adminTemplateTxEntity, error) {
	out := &adminTemplateTxEntity{nextVer: 1}
	current, err := identity.LockManagementProfileCtx(ctx, op.Profile, op.Perm)
	if err != nil {
		return nil, &AdminProfileLockError{Err: err}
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
	out.before, out.nextVer, err = lockTemplateForUpdateCtx(ctx, targetID, expected)
	return out, err
}

func lockTemplateForUpdateCtx(ctx context.Context, id uint64, expected uint32) (map[string]any, uint32, error) {
	row, err := db.Table("pricing_template").
		SelectRaw(`name, remark, CAST(spec_json AS CHAR) AS spec_json, CAST(display_json AS CHAR) AS display_json,
		 CAST(status AS CHAR) AS status, version`).
		WhereEq("id", id).
		WhereNull("deleted_at").
		LockForUpdate().
		First[pricingTemplateLockedEntity](ctx)
	if err != nil {
		return nil, 0, err
	}
	if row.Version != expected {
		return nil, 0, &AdminConflictError{}
	}
	next := row.Version + 1
	if next < row.Version {
		return nil, 0, &AdminConflictError{}
	}
	return map[string]any{
		"ID":          id,
		"Name":        row.Name,
		"Remark":      row.Remark,
		"SpecJSON":    base64.StdEncoding.EncodeToString([]byte(row.SpecJSON)),
		"DisplayJSON": base64.StdEncoding.EncodeToString([]byte(row.DisplayJSON)),
		"Status":      row.Status,
		"Version":     row.Version,
	}, next, nil
}

// SaveAdminTemplate 在单个事务内新建（targetID 为 0）或修改资费模板并写审计，返回模板 ID 与新版本。
// 调用方须已规范化并校验 in.Scheme；版本不符或方案无法生成快照时返回 *AdminConflictError，
// 目标模板不存在时返回 sql.ErrNoRows，锁定操作者失败时返回 *AdminProfileLockError。
func SaveAdminTemplate(ctx context.Context, sqlDB *sql.DB, op AdminOperatorRequest, targetID uint64, in AdminTemplateSaveRequest) (uint64, uint32, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return 0, 0, err
		}
	}
	type saveReplyEntity struct {
		id  uint64
		ver uint32
	}
	saved, err := db.TransactionValue(mysql.ReadCommitted(ctx), func(txCtx context.Context) (saveReplyEntity, error) {
		st, err := beginAdminTemplateTxCtx(txCtx, op, targetID, in.ExpectedVersion)
		if err != nil {
			return saveReplyEntity{}, err
		}
		spec, err := FirstPackageSpec(&in.Scheme)
		if err != nil {
			return saveReplyEntity{}, &AdminConflictError{}
		}
		dispRaw, err := json.Marshal(in.Scheme.Display)
		if err != nil {
			return saveReplyEntity{}, err
		}
		id := targetID
		if id == 0 {
			lastID, err := db.Table("pricing_template").InsertGetID(txCtx, db.Values{
				"name":         in.Scheme.Name,
				"remark":       in.Scheme.Remark,
				"spec_json":    spec,
				"display_json": string(dispRaw),
				"version":      st.nextVer,
			})
			if err != nil {
				return saveReplyEntity{}, err
			}
			id = uint64(lastID)
		} else {
			if _, err := db.Table("pricing_template").WhereEq("id", id).Update(txCtx, db.Values{
				"name":         in.Scheme.Name,
				"remark":       in.Scheme.Remark,
				"spec_json":    spec,
				"display_json": string(dispRaw),
				"version":      st.nextVer,
			}); err != nil {
				return saveReplyEntity{}, err
			}
		}
		if err := audit.AppendCtx(txCtx, st.actor, audit.Change{
			Module:    "pricing_template",
			Action:    "charging_scheme.save",
			TargetID:  id,
			RequestID: op.RequestID,
			Before:    st.before,
			After:     in.Scheme,
		}); err != nil {
			return saveReplyEntity{}, err
		}
		return saveReplyEntity{id: id, ver: st.nextVer}, nil
	})
	if err != nil {
		return 0, 0, err
	}
	return saved.id, saved.ver, nil
}

// ChangeAdminTemplateStatus 在单个事务内修改模板状态并写审计；remove 为 true 时置为 disabled 并软删除。
// 错误语义同 SaveAdminTemplate。
func ChangeAdminTemplateStatus(ctx context.Context, sqlDB *sql.DB, op AdminOperatorRequest, targetID uint64, in AdminTemplateStatusRequest, remove bool) error {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(txCtx context.Context) error {
		st, err := beginAdminTemplateTxCtx(txCtx, op, targetID, in.ExpectedVersion)
		if err != nil {
			return err
		}
		nextStatus := in.Status
		values := db.Values{
			"status":  nextStatus,
			"version": st.nextVer,
		}
		if remove {
			values["status"] = "disabled"
			values["deleted_at"] = dbtime.FormatMySQLParam(dbtime.UTCMillis(time.Now()))
		}
		if _, err := db.Table("pricing_template").WhereEq("id", targetID).Update(txCtx, values); err != nil {
			return err
		}
		return audit.AppendCtx(txCtx, st.actor, audit.Change{
			Module:    "pricing_template",
			Action:    "charging_scheme.status",
			TargetID:  targetID,
			RequestID: op.RequestID,
			Before:    st.before,
			After:     in,
		})
	})
}

// lockAdminStationTargetCtx 在 Laravel 事务上下文内按固定锁序校验发布目标：
// 锁操作者资料 → 非锁定读范围并校验 → `FOR UPDATE` 锁站点 → `FOR SHARE` 锁范围并复核。
func lockAdminStationTargetCtx(ctx context.Context, op AdminOperatorRequest, stationID uint64, deviceID string) (*identity.AdminProfile, error) {
	current, err := identity.LockManagementProfileCtx(ctx, op.Profile, op.Perm)
	if err != nil {
		return nil, &AdminProfileLockError{Err: err}
	}
	dsRead, err := scope.ReadCtx(ctx, current.ID)
	if err != nil {
		return nil, err
	}
	if _, err := RequireAdminTargetCtx(ctx, dsRead, stationID, deviceID); err != nil {
		return nil, err
	}
	if _, err := db.Table("station").
		WhereEq("id", stationID).
		WhereNull("deleted_at").
		LockForUpdate().
		Value[uint64](ctx, "id"); err != nil {
		return nil, err
	}
	dsLocked, err := scope.LockCtx(ctx, current.ID)
	if err != nil {
		return nil, err
	}
	if _, err := RequireAdminTargetCtx(ctx, dsLocked, stationID, deviceID); err != nil {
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
func PublishAdminRule(ctx context.Context, sqlDB *sql.DB, op AdminOperatorRequest, in AdminPublicationRequest) (AdminPublicationReply, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return AdminPublicationReply{}, err
		}
	}
	return db.TransactionValue(mysql.ReadCommitted(ctx), func(txCtx context.Context) (AdminPublicationReply, error) {
		current, err := lockAdminStationTargetCtx(txCtx, op, in.StationID, in.DeviceID)
		if err != nil {
			return AdminPublicationReply{}, err
		}

		canonical, err := GoJSON(in)
		if err != nil {
			return AdminPublicationReply{}, ErrAdminDataUnavailable
		}
		sum := sha256.Sum256([]byte(canonical))
		hashHex := hex.EncodeToString(sum[:])

		prior, err := db.Table("pricing_publication").
			Select("actor_id", "payload_hash", "rule_id", "version").
			WhereEq("request_id", in.RequestID).
			First[pricingPublicationEntity](txCtx)
		if err == nil {
			if prior.ActorID != current.ID || prior.PayloadHash != hashHex {
				return AdminPublicationReply{}, &AdminConflictError{}
			}
			return AdminPublicationReply{ID: prior.RuleID, Version: prior.Version, Replayed: true}, nil
		}
		if !db.IsNotFound(err) {
			return AdminPublicationReply{}, err
		}

		var scheme Scheme
		if in.Scheme != nil {
			scheme = *in.Scheme
		} else {
			tpl, err := db.Table("pricing_template").
				Select("version", "spec_json").
				WhereEq("id", in.TemplateID).
				WhereEq("status", "active").
				WhereNull("deleted_at").
				SharedLock().
				First[pricingTemplateSpecEntity](txCtx)
			if err != nil {
				return AdminPublicationReply{}, err
			}
			if tpl.Version != in.TemplateVersion {
				return AdminPublicationReply{}, &AdminConflictError{}
			}
			var env struct {
				Scheme *Scheme `json:"scheme"`
			}
			if json.Unmarshal([]byte(tpl.SpecJSON), &env) != nil || env.Scheme == nil {
				return AdminPublicationReply{}, ErrAdminDataUnavailable
			}
			scheme = *env.Scheme
		}
		scheme.Normalize()
		if err := scheme.ValidateInput(); err != nil {
			return AdminPublicationReply{}, &AdminConflictError{Suffix: ": " + err.Error()}
		}
		if err := checkStationRuleAdaptersCtx(txCtx, in.StationID, in.DeviceID); err != nil {
			return AdminPublicationReply{}, err
		}
		ver, err := LatestRuleVersionCtx(txCtx, in.StationID, in.DeviceID)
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
		if err := disableActivePricingRulesCtx(txCtx, in.StationID, in.DeviceID); err != nil {
			return AdminPublicationReply{}, err
		}

		var devVal, tplVal any
		if in.DeviceID != "" {
			devVal = in.DeviceID
		}
		if in.TemplateID != 0 {
			tplVal = in.TemplateID
		}
		ruleID, err := db.Table("pricing_rule").InsertGetID(txCtx, db.Values{
			"name":        scheme.Name,
			"station_id":  in.StationID,
			"device_id":   devVal,
			"template_id": tplVal,
			"spec_json":   snapshot,
			"channel":     "default",
			"version":     nextVer,
			"status":      "active",
		})
		if err != nil {
			return AdminPublicationReply{}, err
		}
		if err := db.Table("pricing_publication").Insert(txCtx, db.Values{
			"request_id":   in.RequestID,
			"actor_id":     current.ID,
			"payload_hash": hashHex,
			"rule_id":      ruleID,
			"version":      nextVer,
		}); err != nil {
			if mysql.IsUniqueViolation(err) {
				return AdminPublicationReply{}, &AdminConflictError{}
			}
			return AdminPublicationReply{}, err
		}
		if err := audit.AppendCtx(txCtx, audit.Actor{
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
		return AdminPublicationReply{ID: uint64(ruleID), Version: nextVer, Replayed: false}, nil
	})
}

// InheritAdminStationRule 在 READ COMMITTED 事务内停用设备的专属生效规则，使其继承整站默认方案并写审计。
// 锁序同 PublishAdminRule；整站默认规则缺失或无效时返回 ErrAdminDataUnavailable，其余错误语义同 PublishAdminRule。
func InheritAdminStationRule(ctx context.Context, sqlDB *sql.DB, op AdminOperatorRequest, stationID uint64, in AdminInheritanceRequest) error {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(txCtx context.Context) error {
		current, err := lockAdminStationTargetCtx(txCtx, op, stationID, in.DeviceID)
		if err != nil {
			return err
		}
		if _, err := LoadActiveRuleCtx(txCtx, stationID, ""); err != nil {
			if errors.Is(err, ErrActiveRuleMissing) || errors.Is(err, ErrActiveRuleInvalid) {
				return ErrAdminDataUnavailable
			}
			return err
		}
		if err := checkStationRuleAdaptersCtx(txCtx, stationID, in.DeviceID); err != nil {
			return err
		}
		ver, err := LatestRuleVersionCtx(txCtx, stationID, in.DeviceID)
		if err != nil {
			return err
		}
		if ver != in.ExpectedVersion {
			return &AdminConflictError{}
		}
		if err := disableActivePricingRulesCtx(txCtx, stationID, in.DeviceID); err != nil {
			return err
		}
		return audit.AppendCtx(txCtx, audit.Actor{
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
		})
	})
}

// RequireAdminTarget 校验站点/设备是否在管理员数据范围内，返回设备的协议适配器（整站或设备档案缺失时为空串）。
// 厂商范围受限时不允许整站操作，且设备档案缺失返回 sql.ErrNoRows；越权返回 *AdminForbiddenError。
func RequireAdminTarget(ctx context.Context, sqlDB *sql.DB, ds scope.DataScope, stationID uint64, deviceID string) (string, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return "", err
		}
	}
	return RequireAdminTargetCtx(ctx, ds, stationID, deviceID)
}

// RequireAdminTargetCtx 在上下文携带的 Laravel DB/事务中校验站点与设备的数据范围归属并返回协议适配器。
func RequireAdminTargetCtx(ctx context.Context, ds scope.DataScope, stationID uint64, deviceID string) (string, error) {
	if !ds.AllowsStation(stationID) {
		return "", &AdminForbiddenError{Message: "该站点不在您的数据范围内"}
	}
	if deviceID == "" {
		if len(ds.VendorIDs()) == 0 {
			return "", nil
		}
		return "", &AdminForbiddenError{Message: "厂商数据范围受限，不能修改整站默认配置"}
	}
	type deviceScopeRowEntity struct {
		VendorID        *int64 `db:"vendor_id"`
		ProtocolAdapter string `db:"protocol_adapter"`
	}
	row, err := db.Table("device_meta").
		Select("vendor_id", "protocol_adapter").
		WhereEq("station_id", stationID).
		WhereEq("live_device_id", deviceID).
		First[deviceScopeRowEntity](ctx)
	if db.IsNotFound(err) {
		if len(ds.VendorIDs()) > 0 {
			return "", sql.ErrNoRows
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(ds.VendorIDs()) > 0 {
		if row.VendorID == nil || !ds.AllowsVendor(uint64(*row.VendorID)) {
			return "", &AdminForbiddenError{Message: "该设备厂商不在您的数据范围内"}
		}
	}
	return row.ProtocolAdapter, nil
}

// LatestRuleVersion 返回站点默认（deviceID 为空）或设备专属规则的最大版本号，含已停用规则；无记录时为 0。
func LatestRuleVersion(ctx context.Context, sqlDB *sql.DB, stationID uint64, deviceID string) (uint32, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return 0, err
		}
	}
	return LatestRuleVersionCtx(ctx, stationID, deviceID)
}

// LatestRuleVersionCtx 在上下文携带的 Laravel DB/事务中返回目标站点或设备的最大规则版本号。
func LatestRuleVersionCtx(ctx context.Context, stationID uint64, deviceID string) (uint32, error) {
	q := db.Table("pricing_rule").WhereEq("station_id", stationID)
	if deviceID == "" {
		q = q.WhereNull("device_id")
	} else {
		q = q.WhereEq("device_id", deviceID)
	}
	ver, err := q.OrderByDesc("version").OrderByDesc("id").Value[uint32](ctx, "version")
	if db.IsNotFound(err) {
		return 0, nil
	}
	return ver, err
}

// disableActivePricingRulesCtx 按 ID 升序逐行停用目标的生效规则，保持稳定锁序。
func disableActivePricingRulesCtx(ctx context.Context, stationID uint64, deviceID string) error {
	q := db.Table("pricing_rule").
		WhereEq("station_id", stationID).
		WhereEq("status", "active")
	if deviceID == "" {
		q = q.WhereNull("device_id")
	} else {
		q = q.WhereEq("device_id", deviceID)
	}
	ids, err := q.OrderBy("id").Pluck[uint64](ctx, "id")
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := db.Table("pricing_rule").
			WhereEq("id", id).
			WhereEq("status", "active").
			Update(ctx, db.Values{"status": "disabled"}); err != nil {
			return err
		}
	}
	return nil
}

// checkStationRuleAdaptersCtx 以 `FOR SHARE` 锁定受影响设备档案并核对其协议支持资费下发：
// 整站发布覆盖未被设备专属生效规则覆盖的设备，设备发布只校验该设备（缺失即冲突）。
func checkStationRuleAdaptersCtx(ctx context.Context, stationID uint64, deviceID string) error {
	nowParam := dbtime.FormatMySQLParam(dbtime.UTCMillis(time.Now()))
	q := db.Table("device_meta as d").
		Select("d.device_id", "d.protocol_adapter").
		WhereNull("d.deleted_at").
		WhereEq("d.station_id", stationID)
	if deviceID == "" {
		q = q.WhereRaw(
			`d.device_id NOT IN (SELECT device_id FROM pricing_rule WHERE station_id = ? AND device_id IS NOT NULL
			 AND status = 'active' AND deleted_at IS NULL
			 AND (effective_from IS NULL OR effective_from <= ?)
			 AND (effective_to IS NULL OR effective_to > ?))`,
			stationID, nowParam, nowParam,
		)
	} else {
		q = q.WhereEq("d.live_device_id", deviceID)
	}
	list, err := q.OrderBy("d.id").SharedLock().Get[devAdapterEntity](ctx)
	if err != nil {
		return err
	}
	if deviceID != "" && len(list) == 0 {
		return &AdminConflictError{Suffix: ": record not found"}
	}
	for _, item := range list {
		if _, err := ProtocolCapabilitiesForAdapter(item.Adapter); err != nil {
			return &AdminConflictError{Suffix: fmt.Sprintf(": 设备%s：%s", item.ID, err.Error())}
		}
	}
	return nil
}
