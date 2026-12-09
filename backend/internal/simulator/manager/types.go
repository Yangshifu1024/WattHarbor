// Package manager 管理单进程内的多台设备模拟器生命周期、批量创建、热更新、配置导入导出与状态订阅。
package manager

import "wattharbor/internal/simulator/dc589"

// ProtocolDC589 为当前支持的二轮车充电桩协议标识。
const ProtocolDC589 = "dc589"

// SimulatorConfig 描述单台模拟器的完整配置参数。
type SimulatorConfig struct {
	Name                  string `json:"name"`
	Protocol              string `json:"protocol"`
	Gateway               string `json:"gateway"`
	BoardID               string `json:"board_id"`
	HardwareVersion       string `json:"hardware_version"`
	SoftwareID            string `json:"software_id"`
	SoftwareVersion       uint16 `json:"software_version"`
	ModuleID              string `json:"module_id"`
	SIM                   string `json:"sim"`
	Signal                uint8  `json:"signal"`
	Ports                 uint8  `json:"ports"`
	HeartbeatSeconds      uint16 `json:"heartbeat_seconds"`
	Scenario              string `json:"scenario"`
	ReconnectAfterSeconds uint16 `json:"reconnect_after_seconds"`
	FaultAfterSeconds     uint16 `json:"fault_after_seconds"`
	PowerDeciwatts        uint16 `json:"power_deciwatts"`
}

// ToDC589Options 将管理器配置转换为 DC589 内核运行参数。
func (c SimulatorConfig) ToDC589Options() dc589.Options {
	return dc589.Options{
		Gateway:               c.Gateway,
		BoardID:               c.BoardID,
		HardwareVersion:       c.HardwareVersion,
		SoftwareID:            c.SoftwareID,
		SoftwareVersion:       c.SoftwareVersion,
		ModuleID:              c.ModuleID,
		SIM:                   c.SIM,
		Signal:                c.Signal,
		Ports:                 c.Ports,
		HeartbeatSeconds:      c.HeartbeatSeconds,
		Scenario:              c.Scenario,
		ReconnectAfterSeconds: c.ReconnectAfterSeconds,
		FaultAfterSeconds:     c.FaultAfterSeconds,
		PowerDeciwatts:        c.PowerDeciwatts,
	}
}

// CreateSimulatorRequest 表示创建单台模拟器的请求。
type CreateSimulatorRequest struct {
	Name                  string `json:"name"`
	Protocol              string `json:"protocol"`
	Gateway               string `json:"gateway"`
	BoardID               string `json:"board_id"`
	HardwareVersion       string `json:"hardware_version"`
	SoftwareID            string `json:"software_id"`
	SoftwareVersion       uint16 `json:"software_version"`
	ModuleID              string `json:"module_id"`
	SIM                   string `json:"sim"`
	Signal                uint8  `json:"signal"`
	Ports                 uint8  `json:"ports"`
	HeartbeatSeconds      uint16 `json:"heartbeat_seconds"`
	Scenario              string `json:"scenario"`
	ReconnectAfterSeconds uint16 `json:"reconnect_after_seconds"`
	FaultAfterSeconds     uint16 `json:"fault_after_seconds"`
	PowerDeciwatts        uint16 `json:"power_deciwatts"`
	AutoStart             bool   `json:"auto_start"`
}

// BatchCreateRequest 表示批量创建 N 台板号递增模拟器的请求。
type BatchCreateRequest struct {
	Count                 int    `json:"count"`
	NamePrefix            string `json:"name_prefix"`
	StartBoardID          string `json:"start_board_id"`
	Protocol              string `json:"protocol"`
	Gateway               string `json:"gateway"`
	HardwareVersion       string `json:"hardware_version"`
	SoftwareID            string `json:"software_id"`
	SoftwareVersion       uint16 `json:"software_version"`
	ModuleID              string `json:"module_id"`
	SIM                   string `json:"sim"`
	Signal                uint8  `json:"signal"`
	Ports                 uint8  `json:"ports"`
	HeartbeatSeconds      uint16 `json:"heartbeat_seconds"`
	Scenario              string `json:"scenario"`
	ReconnectAfterSeconds uint16 `json:"reconnect_after_seconds"`
	FaultAfterSeconds     uint16 `json:"fault_after_seconds"`
	PowerDeciwatts        uint16 `json:"power_deciwatts"`
	AutoStart             bool   `json:"auto_start"`
}

// DevPresetRequest 表示一键导入本地联调双设备预设的请求。
type DevPresetRequest struct {
	Gateway   string `json:"gateway"`
	AutoStart bool   `json:"auto_start"`
}

// UpdateSimulatorRequest 表示更新单台模拟器配置的请求。
type UpdateSimulatorRequest struct {
	Name                  string `json:"name"`
	Protocol              string `json:"protocol"`
	Gateway               string `json:"gateway"`
	BoardID               string `json:"board_id"`
	HardwareVersion       string `json:"hardware_version"`
	SoftwareID            string `json:"software_id"`
	SoftwareVersion       uint16 `json:"software_version"`
	ModuleID              string `json:"module_id"`
	SIM                   string `json:"sim"`
	Signal                uint8  `json:"signal"`
	Ports                 uint8  `json:"ports"`
	HeartbeatSeconds      uint16 `json:"heartbeat_seconds"`
	Scenario              string `json:"scenario"`
	ReconnectAfterSeconds uint16 `json:"reconnect_after_seconds"`
	FaultAfterSeconds     uint16 `json:"fault_after_seconds"`
	PowerDeciwatts        uint16 `json:"power_deciwatts"`
	ApplyPowerToPorts     bool   `json:"apply_power_to_ports"`
}

// SimulatorSummaryReply 描述列表及 SSE 推送中的单台模拟器运行摘要。
type SimulatorSummaryReply struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Protocol            string `json:"protocol"`
	Gateway             string `json:"gateway"`
	BoardID             string `json:"board_id"`
	Ports               uint8  `json:"ports"`
	Running             bool   `json:"running"`
	Online              bool   `json:"online"`
	Registered          bool   `json:"registered"`
	TimeSynced          bool   `json:"time_synced"`
	HeartbeatConfirmed  bool   `json:"heartbeat_confirmed"`
	Scenario            string `json:"scenario"`
	ActiveChargingCount int    `json:"active_charging_count"`
	FaultPortCount      int    `json:"fault_port_count"`
	PendingCount        int    `json:"pending_count"`
	LastError           string `json:"last_error"`
	CreatedAt           string `json:"created_at"`
}

// SimulatorDetailReply 描述单台模拟器的完整配置、实时状态与日志详情。
type SimulatorDetailReply struct {
	ID        string           `json:"id"`
	Name      string           `json:"name"`
	Running   bool             `json:"running"`
	CreatedAt string           `json:"created_at"`
	Config    SimulatorConfig  `json:"config"`
	State     dc589.Snapshot   `json:"state"`
	Logs      []dc589.LogEntry `json:"logs"`
}

// FleetStatsReply 描述当前进程内全部模拟器的聚合运行统计。
type FleetStatsReply struct {
	Total         int `json:"total"`
	Running       int `json:"running"`
	Online        int `json:"online"`
	ChargingPorts int `json:"charging_ports"`
}

// SimulatorListReply 描述设备列表及统计信息。
type SimulatorListReply struct {
	Items []SimulatorSummaryReply `json:"items"`
	Stats FleetStatsReply         `json:"stats"`
}

// ExportConfigReply 描述导出的 JSON 配置集合。
type ExportConfigReply struct {
	Version    int                      `json:"version"`
	ExportedAt string                   `json:"exported_at"`
	Simulators []CreateSimulatorRequest `json:"simulators"`
}

// ImportConfigRequest 表示导入模拟器配置 JSON 的请求。
type ImportConfigRequest struct {
	Mode       string                   `json:"mode"` // append | replace
	Simulators []CreateSimulatorRequest `json:"simulators"`
}

// ActionReply 描述批量操作或全量启停的结果摘要。
type ActionReply struct {
	Message     string                  `json:"message"`
	Created     int                     `json:"created,omitempty"`
	Skipped     int                     `json:"skipped,omitempty"`
	Affected    int                     `json:"affected,omitempty"`
	Reconnected bool                    `json:"reconnected,omitempty"`
	Items       []SimulatorSummaryReply `json:"items,omitempty"`
}
