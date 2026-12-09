package device

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"go.laravel.com/db"

	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

var (
	// ErrScanNotFound 表示扫码编码不存在。
	ErrScanNotFound = errors.New("扫码编码不存在")
	// ErrScanNoGateway 表示 Gateway 扫码服务未配置。
	ErrScanNoGateway = errors.New("Gateway 扫码服务尚未配置")
)

// DiscoveryPort 描述扫码返回的单个端口物理及运营可用状态。
type DiscoveryPort struct {
	PortID       string `json:"port_id"`
	DeviceID     string `json:"device_id"`
	PortNo       uint8  `json:"port_no"`
	PortStatus   string `json:"port_status"`
	Online       bool   `json:"online"`
	Available    bool   `json:"available"`
	DeviceStatus string `json:"device_status"`
}

// ScanReply 描述匿名扫码解析后的设备及端口信息。
type ScanReply struct {
	Kind         string          `json:"kind"`
	DeviceID     string          `json:"device_id"`
	StationID    uint64          `json:"station_id"`
	DeviceStatus string          `json:"device_status"`
	Port         *DiscoveryPort  `json:"port,omitempty"`
	Ports        []DiscoveryPort `json:"ports,omitempty"`
}

// LookupScan 从 Gateway 查询物理连接和端口，并结合 Central `device_meta` 运营状态收敛可用性。
func LookupScan(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, code string) (*ScanReply, error) {
	if gw == nil {
		return nil, ErrScanNoGateway
	}
	q := url.Values{}
	q.Set("code", code)
	req, err := gw.BuildRequest(ctx, http.MethodGet, []string{"api", "v1", "internal", "scan", "resolve"}, q, nil)
	if err != nil {
		return nil, err
	}
	resp, err := gw.Send(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrScanNotFound
	}
	scan, err := serviceclient.BoundedJSON[ScanReply](resp, http.StatusOK, 64<<10)
	if err != nil {
		return nil, err
	}
	if scan.DeviceID == "" {
		return nil, errors.New("Gateway 扫码结果缺少设备编号")
	}
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, fmt.Errorf("读取设备运营状态失败: %w", err)
		}
	}
	status, err := db.Table("device_meta").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("live_device_id", scan.DeviceID).
		First[string](ctx)
	if err != nil {
		return nil, fmt.Errorf("读取设备运营状态失败: %w", err)
	}
	if scan.Port != nil {
		scan.Port.DeviceStatus = status
		scan.Port.Available = scan.Port.Available && status == "enabled"
	}
	for i := range scan.Ports {
		scan.Ports[i].DeviceStatus = status
		scan.Ports[i].Available = scan.Ports[i].Available && status == "enabled"
	}
	scan.DeviceStatus = status
	return &scan, nil
}

// CodeValid 校验端口或设备编码是否合法（1–64 位字母数字及 _ : -）。
func CodeValid(code string) bool {
	if len(code) < 1 || len(code) > 64 {
		return false
	}
	for i := 0; i < len(code); i++ {
		b := code[i]
		if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == ':' || b == '-') {
			return false
		}
	}
	return true
}

// CanonicalScanCode 提取直接编码或 HTTPS 二维码链接中的唯一 `code` 查询参数；拒绝带用户信息或片段的链接。
func CanonicalScanCode(raw string) (string, bool) {
	if CodeValid(raw) {
		return raw, true
	}
	if len(raw) > 2048 || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\x00\r\n\t") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return "", false
	}
	_, authority, ok := strings.Cut(raw, "://")
	if !ok {
		return "", false
	}
	hostPart := authority
	if idx := strings.IndexAny(authority, "/?#"); idx >= 0 {
		hostPart = authority[:idx]
	}
	if strings.Contains(hostPart, "@") {
		return "", false
	}
	vals, ok := u.Query()["code"]
	if !ok || len(vals) != 1 || !CodeValid(vals[0]) {
		return "", false
	}
	return vals[0], true
}
