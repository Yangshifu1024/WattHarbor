package device

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"wattharbor/internal/protocol/dc589"
)

const (
	// DefaultIdleHeartbeatSeconds 为默认设备空闲心跳上报间隔（秒）。
	DefaultIdleHeartbeatSeconds uint16 = 60
	// DefaultChargingHeartbeatSeconds 为默认设备充电中心跳上报间隔（秒）。
	DefaultChargingHeartbeatSeconds uint16 = 15
	// MinIdleHeartbeatSeconds 为允许配置的最小空闲心跳间隔（秒）。
	MinIdleHeartbeatSeconds uint16 = 10
	// MaxIdleHeartbeatSeconds 为允许配置的最大空闲心跳间隔（秒）。
	MaxIdleHeartbeatSeconds uint16 = 300
	// MinChargingHeartbeatSeconds 为允许配置的最小充电中心跳间隔（秒）。
	MinChargingHeartbeatSeconds uint16 = 5
	// MaxChargingHeartbeatSeconds 为允许配置的最大充电中心跳间隔（秒）。
	MaxChargingHeartbeatSeconds uint16 = 60
	// MaxRemovePowerDeciWatts 为允许配置的移除检测功率上限（0.1 W 单位，对应 999.9 W）。
	MaxRemovePowerDeciWatts uint16 = 9999
	// MaxBatchConfigTargets 为单次批量下发允许的最大设备数量。
	MaxBatchConfigTargets = 100
)

var (
	// ErrInvalidConfig 表示参数配置或远程控制入参未通过协议规则校验。
	ErrInvalidConfig = errors.New("设备参数校验失败")
	// ErrConfigVersionConflict 表示期望配置版本或模板更新时间与库内最新状态冲突。
	ErrConfigVersionConflict = errors.New("参数配置或模板已被他人修改，请刷新后重试")
	// ErrTemplateNameConflict 表示有效参数模板名称重复。
	ErrTemplateNameConflict = errors.New("模板名称已存在，请更换名称")
	// ErrDeviceCharging 表示设备存在正在充电端口，禁止执行断电类远程控制。
	ErrDeviceCharging = errors.New("设备存在正在充电的端口，禁止执行远程复位或升级")
	// ErrDeviceOffline 表示目标设备当前离线。
	ErrDeviceOffline = errors.New("设备当前不在线")
	// ErrUnsupportedProtocol 表示当前设备通信协议不支持 DC589 参数配置。
	ErrUnsupportedProtocol = errors.New("仅 DC589 协议设备支持参数设置与远程控制")
)

// DeviceConfigSpec 汇总单台 DC589 设备的完整期望参数（33 字节本地参数表 + E0 移除检测功率 + A6 心跳周期）。
type DeviceConfigSpec struct {
	Local                    dc589.LocalConfigSpec `json:"local"`
	RemovePowerDeciWatts     uint16                `json:"remove_power_deciwatts"`
	IdleHeartbeatSeconds     uint16                `json:"idle_heartbeat_seconds"`
	ChargingHeartbeatSeconds uint16                `json:"charging_heartbeat_seconds"`
}

// DefaultDeviceConfigSpec 返回协议默认全量设备参数配置。
func DefaultDeviceConfigSpec() DeviceConfigSpec {
	return DeviceConfigSpec{
		Local:                    dc589.DefaultLocalConfigSpec(),
		RemovePowerDeciWatts:     0,
		IdleHeartbeatSeconds:     DefaultIdleHeartbeatSeconds,
		ChargingHeartbeatSeconds: DefaultChargingHeartbeatSeconds,
	}
}

// Validate 对设备全量参数执行与 DC589 协议及 Gateway 心跳安全边界完全一致的校验。
func (c DeviceConfigSpec) Validate() error {
	if _, err := dc589.NewParameters(c.Local); err != nil {
		var rej *dc589.ConfigRejectedError
		if errors.As(err, &rej) {
			return fmt.Errorf("%w：%s（协议码 %d）", ErrInvalidConfig, dc589.ConfigRejectionMessage(rej.Code), rej.Code)
		}
		return fmt.Errorf("%w：%s", ErrInvalidConfig, err.Error())
	}
	if c.RemovePowerDeciWatts == dc589.PowerControlFailure || c.RemovePowerDeciWatts > MaxRemovePowerDeciWatts {
		return fmt.Errorf("%w：移除检测功率必须为 0 至 %.1f W（且不可使用保留值）", ErrInvalidConfig, float64(MaxRemovePowerDeciWatts)/10.0)
	}
	if c.IdleHeartbeatSeconds < MinIdleHeartbeatSeconds || c.IdleHeartbeatSeconds > MaxIdleHeartbeatSeconds {
		return fmt.Errorf("%w：空闲心跳间隔必须为 %d 至 %d 秒", ErrInvalidConfig, MinIdleHeartbeatSeconds, MaxIdleHeartbeatSeconds)
	}
	if c.ChargingHeartbeatSeconds < MinChargingHeartbeatSeconds || c.ChargingHeartbeatSeconds > MaxChargingHeartbeatSeconds {
		return fmt.Errorf("%w：充电中心跳间隔必须为 %d 至 %d 秒", ErrInvalidConfig, MinChargingHeartbeatSeconds, MaxChargingHeartbeatSeconds)
	}
	if c.ChargingHeartbeatSeconds > c.IdleHeartbeatSeconds {
		return fmt.Errorf("%w：充电中心跳间隔不应大于空闲心跳间隔", ErrInvalidConfig)
	}
	return nil
}

// AuditSnapshot 生成脱敏后的审计日志快照（分体板密码替换为 "******"）。
func (c DeviceConfigSpec) AuditSnapshot() map[string]any {
	return map[string]any{
		"local": map[string]any{
			"run_mode":              c.Local.RunMode,
			"volume":                c.Local.Volume,
			"local_coin_quantity":   c.Local.LocalCoinQuantity,
			"local_card_quantity":   c.Local.LocalCardQuantity,
			"card_deduct_deci_yuan": c.Local.CardDeductDeciYuan,
			"card_refund":           c.Local.CardRefund,
			"tier_deci_watts":       c.Local.TierDeciWatts,
			"tier_ratio_percent":    c.Local.TierRatioPercent,
			"stop_when_full":        c.Local.StopWhenFull,
			"float_deci_watts":      c.Local.FloatDeciWatts,
			"float_seconds":         c.Local.FloatSeconds,
			"remove_seconds":        c.Local.RemoveSeconds,
			"password":              "******",
			"temperature_guard":     c.Local.TemperatureGuard,
		},
		"remove_power_deciwatts":     c.RemovePowerDeciWatts,
		"idle_heartbeat_seconds":     c.IdleHeartbeatSeconds,
		"charging_heartbeat_seconds": c.ChargingHeartbeatSeconds,
	}
}

// DeviceConfigStateEntity 表示 device_config_state 表映射实体。
type DeviceConfigStateEntity struct {
	DeviceID                     string                 `json:"device_id"`
	ProtocolAdapter              string                 `json:"protocol_adapter"`
	DesiredVersion               uint64                 `json:"desired_version"`
	Desired                      *DeviceConfigSpec      `json:"desired"`
	SourceTemplateID             *uint64                `json:"source_template_id"`
	SourceTemplateName           *string                `json:"source_template_name"`
	ReportedLocal                *dc589.LocalConfigSpec `json:"reported_local"`
	ReportedRemovePowerDeciwatts *uint16                `json:"reported_remove_power_deciwatts"`
	ReportedAt                   *time.Time             `json:"reported_at"`
	SyncStatus                   string                 `json:"sync_status"`
	LocalSyncStatus              string                 `json:"local_sync_status"`
	RemovePowerSyncStatus        string                 `json:"remove_power_sync_status"`
	HeartbeatSyncStatus          string                 `json:"heartbeat_sync_status"`
	SyncedVersion                uint64                 `json:"synced_version"`
	LastErrorCode                *uint8                 `json:"last_error_code"`
	LastErrorMsg                 *string                `json:"last_error_msg"`
	LastSyncedAt                 *time.Time             `json:"last_synced_at"`
	UpdatedAt                    *time.Time             `json:"updated_at"`
}

// DeviceConfigReply 为管理端返回的单设备参数全量状态响应。
type DeviceConfigReply struct {
	DeviceID                     string                 `json:"device_id"`
	ProtocolAdapter              string                 `json:"protocol_adapter"`
	Online                       bool                   `json:"online"`
	HasChargingPort              bool                   `json:"has_charging_port"`
	DesiredVersion               uint64                 `json:"desired_version"`
	Desired                      *DeviceConfigSpec      `json:"desired"`
	Defaults                     DeviceConfigSpec       `json:"defaults"`
	SourceTemplateID             *uint64                `json:"source_template_id"`
	SourceTemplateName           *string                `json:"source_template_name"`
	ReportedLocal                *dc589.LocalConfigSpec `json:"reported_local"`
	ReportedRemovePowerDeciwatts *uint16                `json:"reported_remove_power_deciwatts"`
	ReportedAt                   *time.Time             `json:"reported_at"`
	SyncStatus                   string                 `json:"sync_status"`
	LocalSyncStatus              string                 `json:"local_sync_status"`
	RemovePowerSyncStatus        string                 `json:"remove_power_sync_status"`
	HeartbeatSyncStatus          string                 `json:"heartbeat_sync_status"`
	SyncedVersion                uint64                 `json:"synced_version"`
	LastErrorCode                *uint8                 `json:"last_error_code"`
	LastErrorMsg                 *string                `json:"last_error_msg"`
	LastSyncedAt                 *time.Time             `json:"last_synced_at"`
	UpdatedAt                    *time.Time             `json:"updated_at"`
}

// SaveDeviceConfigRequest 为单设备期望配置保存请求。
type SaveDeviceConfigRequest struct {
	Config           *DeviceConfigSpec `json:"config"`
	ExpectedVersion  *uint64           `json:"expected_version"`
	SourceTemplateID *uint64           `json:"source_template_id,omitempty"`
}

// ParseAndValidate 校验单设备配置保存请求的完整性与协议规则。
func (r SaveDeviceConfigRequest) ParseAndValidate() (DeviceConfigSpec, uint64, string) {
	if r.Config == nil || r.ExpectedVersion == nil {
		return DeviceConfigSpec{}, 0, "请提供完整参数配置及 expected_version"
	}
	if err := r.Config.Validate(); err != nil {
		return DeviceConfigSpec{}, 0, err.Error()
	}
	return *r.Config, *r.ExpectedVersion, ""
}

// DeviceRemoteControlRequest 为管理端下发 A2 远程复位/升级控制请求。
type DeviceRemoteControlRequest struct {
	Action          *string `json:"action"`
	UseNewUpgradeID bool    `json:"use_new_upgrade_id"`
	UpgradeID       *string `json:"upgrade_id"`
}

// ParseCommand 校验并转换为纯协议层的 RemoteControlCommand。
func (r DeviceRemoteControlRequest) ParseCommand() (dc589.RemoteControlCommand, string, string) {
	if r.Action == nil {
		return dc589.RemoteControlCommand{}, "", "请选择远程控制类型"
	}
	actionName := strings.TrimSpace(*r.Action)
	var code uint8
	switch actionName {
	case "reset":
		code = dc589.RemoteControlReset
	case "upgrade_mode_1":
		code = dc589.RemoteControlUpgradeMode1
	case "upgrade_mode_2":
		code = dc589.RemoteControlUpgradeMode2
	default:
		return dc589.RemoteControlCommand{}, "", "远程控制类型仅支持 reset、upgrade_mode_1 或 upgrade_mode_2"
	}
	upgID := ""
	if r.UpgradeID != nil {
		upgID = strings.TrimSpace(*r.UpgradeID)
	}
	cmd := dc589.RemoteControlCommand{
		Action:          code,
		UseNewUpgradeID: r.UseNewUpgradeID,
		UpgradeID:       upgID,
	}
	if _, err := dc589.RemoteControlFrame([6]byte{}, cmd); err != nil {
		return dc589.RemoteControlCommand{}, "", err.Error()
	}
	return cmd, actionName, ""
}

// DeviceRemoteControlReply 为管理端 A2 远程控制接口响应。
type DeviceRemoteControlReply struct {
	DeviceID  string `json:"device_id"`
	Action    string `json:"action"`
	UpgradeID string `json:"upgrade_id,omitempty"`
	Accepted  bool   `json:"accepted"`
	Message   string `json:"message"`
}

// ConfigTemplateEntity 表示 device_config_template 实体及接口响应视图。
type ConfigTemplateEntity struct {
	ID              uint64           `json:"id"`
	Name            string           `json:"name"`
	ProtocolAdapter string           `json:"protocol_adapter"`
	Description     *string          `json:"description"`
	Config          DeviceConfigSpec `json:"config"`
	CreatedBy       uint64           `json:"created_by"`
	UpdatedBy       uint64           `json:"updated_by"`
	CreatedAt       time.Time        `json:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at"`
}

// AuditSnapshot 返回脱敏后的参数模板审计记录快照。
func (t ConfigTemplateEntity) AuditSnapshot() map[string]any {
	return map[string]any{
		"id":               t.ID,
		"name":             t.Name,
		"protocol_adapter": t.ProtocolAdapter,
		"description":      t.Description,
		"config":           t.Config.AuditSnapshot(),
		"updated_at":       t.UpdatedAt,
	}
}

// SaveConfigTemplateRequest 为创建或编辑设备参数模板的请求。
type SaveConfigTemplateRequest struct {
	Name              *string           `json:"name"`
	Description       *string           `json:"description"`
	Config            *DeviceConfigSpec `json:"config"`
	ExpectedUpdatedAt *time.Time        `json:"expected_updated_at"`
}

// ParseAndValidate 校验模板名称、说明及参数表合法性。
func (r SaveConfigTemplateRequest) ParseAndValidate(requireExpectedUpdatedAt bool) (string, *string, DeviceConfigSpec, *time.Time, string) {
	if r.Name == nil || r.Config == nil {
		return "", nil, DeviceConfigSpec{}, nil, "请提供模板名称与完整参数配置"
	}
	name := strings.TrimSpace(*r.Name)
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return "", nil, DeviceConfigSpec{}, nil, "模板名称须为 1–64 个字符"
	}
	var desc *string
	if r.Description != nil {
		d := strings.TrimSpace(*r.Description)
		if utf8.RuneCountInString(d) > 255 {
			return "", nil, DeviceConfigSpec{}, nil, "模板说明最多 255 个字符"
		}
		if d != "" {
			desc = &d
		}
	}
	if err := r.Config.Validate(); err != nil {
		return "", nil, DeviceConfigSpec{}, nil, err.Error()
	}
	if requireExpectedUpdatedAt && (r.ExpectedUpdatedAt == nil || r.ExpectedUpdatedAt.IsZero()) {
		return "", nil, DeviceConfigSpec{}, nil, "请提供模板原更新时间 expected_updated_at"
	}
	return name, desc, *r.Config, r.ExpectedUpdatedAt, ""
}

// BatchApplyConfigRequest 为按设备列表或站点批量下发参数的请求。
type BatchApplyConfigRequest struct {
	DeviceIDs  []string          `json:"device_ids"`
	StationID  *uint64           `json:"station_id"`
	TemplateID *uint64           `json:"template_id"`
	Config     *DeviceConfigSpec `json:"config"`
}

// ValidateTargetsAndSource 校验目标选择器与参数来源（均不可混传或全空）。
func (r BatchApplyConfigRequest) ValidateTargetsAndSource() string {
	hasDevices := len(r.DeviceIDs) > 0
	hasStation := r.StationID != nil && *r.StationID > 0
	if hasDevices == hasStation {
		return "请二选一指定 device_ids（多选设备）或 station_id（整站下发）"
	}
	if hasDevices {
		if len(r.DeviceIDs) > MaxBatchConfigTargets {
			return fmt.Sprintf("单次批量下发最多支持 %d 台设备", MaxBatchConfigTargets)
		}
		for _, id := range r.DeviceIDs {
			t := strings.TrimSpace(id)
			if t == "" || len(t) > 64 {
				return "设备编号列表存在空值或超长编号"
			}
		}
	}
	hasTemplate := r.TemplateID != nil && *r.TemplateID > 0
	hasConfig := r.Config != nil
	if hasTemplate == hasConfig {
		return "请二选一指定 template_id 或自定义 config"
	}
	if hasConfig {
		if err := r.Config.Validate(); err != nil {
			return err.Error()
		}
	}
	return ""
}

// BatchApplyDeviceOutcome 表示批量下发中单台设备的同步结果明细。
type BatchApplyDeviceOutcome struct {
	DeviceID   string  `json:"device_id"`
	Online     bool    `json:"online"`
	SyncStatus string  `json:"sync_status"`
	ErrorMsg   *string `json:"error_msg,omitempty"`
}

// BatchApplyConfigReply 表示批量套用参数的执行结果汇总。
type BatchApplyConfigReply struct {
	Total              int                       `json:"total"`
	SyncedCount        int                       `json:"synced_count"`
	PendingCount       int                       `json:"pending_count"`
	FailedCount        int                       `json:"failed_count"`
	SourceTemplateID   *uint64                   `json:"source_template_id,omitempty"`
	SourceTemplateName *string                   `json:"source_template_name,omitempty"`
	Items              []BatchApplyDeviceOutcome `json:"items"`
}

// ConfigSyncReply 表示调用 Gateway /config/sync 返回的状态汇总。
type ConfigSyncReply struct {
	DeviceID              string     `json:"device_id"`
	Online                bool       `json:"online"`
	DesiredVersion        uint64     `json:"desired_version"`
	SyncStatus            string     `json:"sync_status"`
	LocalSyncStatus       string     `json:"local_sync_status"`
	RemovePowerSyncStatus string     `json:"remove_power_sync_status"`
	HeartbeatSyncStatus   string     `json:"heartbeat_sync_status"`
	SyncedVersion         uint64     `json:"synced_version"`
	LastErrorCode         *uint8     `json:"last_error_code,omitempty"`
	LastErrorMsg          *string    `json:"last_error_msg,omitempty"`
	LastSyncedAt          *time.Time `json:"last_synced_at,omitempty"`
}

// LiveConfigReadReply 表示调用 Gateway /config/read 返回的实机读取快照。
type LiveConfigReadReply struct {
	DeviceID                 string                `json:"device_id"`
	Local                    dc589.LocalConfigSpec `json:"local"`
	RemovePowerDeciWatts     *uint16               `json:"remove_power_deciwatts,omitempty"`
	IdleHeartbeatSeconds     uint16                `json:"idle_heartbeat_seconds"`
	ChargingHeartbeatSeconds uint16                `json:"charging_heartbeat_seconds"`
	ReportedAt               time.Time             `json:"reported_at"`
}
