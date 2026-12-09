// Package prepare 通过 Central 管理端 HTTP API 幂等初始化本地双模拟器联调基础数据。
package prepare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	defaultAPIBaseURL = "http://127.0.0.1:8080/api/v1"
	defaultUsername   = "admin"
	defaultPassword   = "ChangeMe!Admin2026"

	localVendorCode   = "LOCAL_DC589"
	localStationName  = "双模拟器联调站"
	localSchemeName   = "双模拟器测试方案"
	simulatorDevice1  = "5348240514082652"
	simulatorDevice2  = "5348240514082653"
	simulatorPortNum  = 2
	responseReadLimit = 2 << 20
)

// Options 描述 `central dev-prepare` 命令的运行参数。
type Options struct {
	APIBaseURL string
	Username   string
	Password   string
	HTTPClient *http.Client
	Stdout     io.Writer
}

type apiEnvelopeReply struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type loginReply struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
}

type vendorCreateRequest struct {
	VendorCode   string `json:"vendor_code"`
	VendorName   string `json:"vendor_name"`
	AdapterClass string `json:"adapter_class"`
	Protocol     string `json:"protocol"`
	Status       string `json:"status"`
}

type vendorEntity struct {
	ID         uint64 `json:"id"`
	VendorCode string `json:"vendor_code"`
}

type vendorListReply struct {
	Items []vendorEntity `json:"items"`
}

type stationCreateRequest struct {
	Name      string  `json:"name"`
	Address   string  `json:"address"`
	Longitude float64 `json:"longitude"`
	Latitude  float64 `json:"latitude"`
	Status    string  `json:"status"`
}

type stationEntity struct {
	ID   uint64 `json:"id"`
	Name string `json:"name"`
}

type stationListReply struct {
	Items []stationEntity `json:"items"`
}

type deviceEntity struct {
	DeviceID string `json:"device_id"`
}

type deviceListReply struct {
	Items []deviceEntity `json:"items"`
}

type deviceImportEntryEntity struct {
	DeviceID  string `json:"device_id"`
	VendorID  uint64 `json:"vendor_id"`
	StationID uint64 `json:"station_id"`
	PortCount int    `json:"port_count"`
	Model     string `json:"model"`
}

type deviceImportRequest struct {
	ImportID string                    `json:"import_id"`
	Devices  []deviceImportEntryEntity `json:"devices"`
}

type pricingTierEntity struct {
	MaxWatts      int   `json:"max_watts"`
	ElectricCents int64 `json:"electric_cents"`
	ServiceCents  int64 `json:"service_cents"`
}

type pricingPeriodEntity struct {
	EndMinute int                 `json:"end_minute"`
	Tiers     []pricingTierEntity `json:"tiers"`
}

type pricingAmountEntity struct {
	Algorithm string                `json:"algorithm"`
	Periods   []pricingPeriodEntity `json:"periods"`
}

type pricingEnergyEntity struct {
	ElectricCents int64 `json:"electric_cents"`
	ServiceCents  int64 `json:"service_cents"`
}

type pricingPackageEntity struct {
	ID         uint64 `json:"id"`
	Name       string `json:"name"`
	Mode       string `json:"mode"`
	PriceCents int64  `json:"price_cents"`
	KWh        int64  `json:"kwh,omitempty"`
	Minutes    int    `json:"minutes,omitempty"`
}

type pricingPolicyEntity struct {
	FreeMinutes     int   `json:"free_minutes"`
	MinElectricCent int64 `json:"min_electric_cents"`
	MaxMinutes      int   `json:"max_minutes"`
	ChannelBP       int   `json:"channel_bp"`
	LossRateBP      int   `json:"loss_rate_bp"`
}

type pricingCardEntity struct {
	PackageID  uint64 `json:"package_id"`
	MaxMinutes int    `json:"max_minutes"`
}

type pricingDisplayEntity struct {
	ShowEnergy     bool `json:"show_energy"`
	ShowPower      bool `json:"show_power"`
	ShowTariff     bool `json:"show_tariff"`
	ShowFeeSplit   bool `json:"show_fee_split"`
	FeeSplitInline bool `json:"fee_split_inline"`
	ShowFeeOnEnd   bool `json:"show_fee_on_end"`
	ShowMethod     bool `json:"show_method"`
	ShowRule       bool `json:"show_rule"`
}

type pricingSchemeEntity struct {
	Name     string                 `json:"name"`
	Amount   pricingAmountEntity    `json:"amount"`
	Energy   pricingEnergyEntity    `json:"energy"`
	Packages []pricingPackageEntity `json:"packages"`
	Policy   pricingPolicyEntity    `json:"policy"`
	Stop     struct{}               `json:"stop"`
	Card     pricingCardEntity      `json:"card"`
	Display  pricingDisplayEntity   `json:"display"`
}

type pricingTemplateCreateRequest struct {
	Scheme pricingSchemeEntity `json:"scheme"`
}

type pricingTemplateEntity struct {
	ID      uint64              `json:"id"`
	Version int                 `json:"version"`
	Scheme  pricingSchemeEntity `json:"scheme"`
}

type pricingTemplateListReply struct {
	Items []pricingTemplateEntity `json:"items"`
}

type effectiveSchemeReply struct {
	Scheme json.RawMessage `json:"scheme"`
}

type pricingApplyRequest struct {
	RequestID       string `json:"request_id"`
	StationID       uint64 `json:"station_id"`
	TemplateID      uint64 `json:"template_id"`
	TemplateVersion int    `json:"template_version"`
	ExpectedVersion int    `json:"expected_version"`
}

type apiClient struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

// Run 通过 Central 管理端接口幂等准备双模拟器联调所需的厂商、站点、设备与默认计费方案。
func Run(ctx context.Context, opts Options) error {
	baseURL := strings.TrimSpace(opts.APIBaseURL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("DEV_API_BASE_URL"))
	}
	if baseURL == "" {
		baseURL = defaultAPIBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	username := strings.TrimSpace(opts.Username)
	if username == "" {
		username = strings.TrimSpace(os.Getenv("ADMIN_BOOTSTRAP_USER"))
	}
	if username == "" {
		username = defaultUsername
	}

	password := opts.Password
	if password == "" {
		password = os.Getenv("ADMIN_BOOTSTRAP_PASSWORD")
	}
	if password == "" {
		password = defaultPassword
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}

	client := &apiClient{baseURL: baseURL, httpClient: httpClient}
	var auth loginReply
	if err := client.call(ctx, http.MethodPost, "/admin/auth/login", loginRequest{
		Username: username,
		Password: password,
	}, &auth); err != nil {
		return err
	}
	client.token = auth.Token
	if client.token == "" {
		client.token = auth.AccessToken
	}
	if client.token == "" {
		return fmt.Errorf("管理员登录响应缺少 token")
	}

	vendor, err := ensureVendor(ctx, client)
	if err != nil {
		return err
	}
	station, err := ensureStation(ctx, client)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "station %d (%s), vendor %d\n", station.ID, station.Name, vendor.ID)

	imported, err := ensureDevices(ctx, client, vendor.ID, station.ID)
	if err != nil {
		return err
	}
	if imported > 0 {
		_, _ = fmt.Fprintf(stdout, "imported %d simulator device(s)\n", imported)
	}

	tpl, err := ensureSchemeTemplate(ctx, client)
	if err != nil {
		return err
	}
	if err := ensureStationScheme(ctx, client, station.ID, tpl); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "ready [%s, %s]\n", simulatorDevice1, simulatorDevice2)
	return nil
}

func ensureVendor(ctx context.Context, client *apiClient) (vendorEntity, error) {
	var list vendorListReply
	if err := client.call(ctx, http.MethodGet, "/admin/vendors", nil, &list); err != nil {
		return vendorEntity{}, err
	}
	for _, v := range list.Items {
		if v.VendorCode == localVendorCode {
			return v, nil
		}
	}
	var created vendorEntity
	if err := client.call(ctx, http.MethodPost, "/admin/vendors", vendorCreateRequest{
		VendorCode:   localVendorCode,
		VendorName:   "本地 DC589 模拟设备",
		AdapterClass: "dc589",
		Protocol:     "tcp",
		Status:       "enabled",
	}, &created); err != nil {
		return vendorEntity{}, err
	}
	return created, nil
}

func ensureStation(ctx context.Context, client *apiClient) (stationEntity, error) {
	var list stationListReply
	if err := client.call(ctx, http.MethodGet, "/admin/stations", nil, &list); err != nil {
		return stationEntity{}, err
	}
	for _, s := range list.Items {
		if s.Name == localStationName {
			return s, nil
		}
	}
	var created stationEntity
	if err := client.call(ctx, http.MethodPost, "/admin/stations", stationCreateRequest{
		Name:      localStationName,
		Address:   "本地开发环境",
		Longitude: 116.397,
		Latitude:  39.908,
		Status:    "active",
	}, &created); err != nil {
		return stationEntity{}, err
	}
	return created, nil
}

func ensureDevices(ctx context.Context, client *apiClient, vendorID, stationID uint64) (int, error) {
	var list deviceListReply
	if err := client.call(ctx, http.MethodGet, "/admin/devices", nil, &list); err != nil {
		return 0, err
	}
	existing := make(map[string]struct{}, len(list.Items))
	for _, d := range list.Items {
		existing[d.DeviceID] = struct{}{}
	}
	var missing []deviceImportEntryEntity
	for _, id := range []string{simulatorDevice1, simulatorDevice2} {
		if _, ok := existing[id]; ok {
			continue
		}
		missing = append(missing, deviceImportEntryEntity{
			DeviceID:  id,
			VendorID:  vendorID,
			StationID: stationID,
			PortCount: simulatorPortNum,
			Model:     "DC589 模拟器",
		})
	}
	if len(missing) == 0 {
		return 0, nil
	}
	if err := client.call(ctx, http.MethodPost, "/admin/device-imports", deviceImportRequest{
		ImportID: uuid.NewString(),
		Devices:  missing,
	}, nil); err != nil {
		return 0, err
	}
	return len(missing), nil
}

func ensureSchemeTemplate(ctx context.Context, client *apiClient) (pricingTemplateEntity, error) {
	var list pricingTemplateListReply
	if err := client.call(ctx, http.MethodGet, "/admin/settings/charging-schemes", nil, &list); err != nil {
		return pricingTemplateEntity{}, err
	}
	for _, tpl := range list.Items {
		if tpl.Scheme.Name == localSchemeName {
			return tpl, nil
		}
	}
	var created pricingTemplateEntity
	if err := client.call(ctx, http.MethodPost, "/admin/settings/charging-schemes", pricingTemplateCreateRequest{
		Scheme: defaultScheme(),
	}, &created); err != nil {
		return pricingTemplateEntity{}, err
	}
	if created.Version <= 0 {
		created.Version = 1
	}
	return created, nil
}

func ensureStationScheme(ctx context.Context, client *apiClient, stationID uint64, tpl pricingTemplateEntity) error {
	var effective effectiveSchemeReply
	path := fmt.Sprintf("/admin/stations/%d/charging-scheme", stationID)
	if err := client.call(ctx, http.MethodGet, path, nil, &effective); err != nil {
		return err
	}
	rawScheme := strings.TrimSpace(string(effective.Scheme))
	if rawScheme != "" && rawScheme != "null" {
		return nil
	}
	return client.call(ctx, http.MethodPost, "/admin/settings/charging-schemes/apply", pricingApplyRequest{
		RequestID:       uuid.NewString(),
		StationID:       stationID,
		TemplateID:      tpl.ID,
		TemplateVersion: tpl.Version,
		ExpectedVersion: 0,
	}, nil)
}

func defaultScheme() pricingSchemeEntity {
	return pricingSchemeEntity{
		Name: localSchemeName,
		Amount: pricingAmountEntity{
			Algorithm: "server_max_power",
			Periods: []pricingPeriodEntity{
				{
					EndMinute: 1440,
					Tiers: []pricingTierEntity{
						{MaxWatts: 200, ElectricCents: 50, ServiceCents: 10},
						{MaxWatts: 1000, ElectricCents: 100, ServiceCents: 20},
						{MaxWatts: 3500, ElectricCents: 200, ServiceCents: 30},
					},
				},
			},
		},
		Energy: pricingEnergyEntity{
			ElectricCents: 100,
			ServiceCents:  10,
		},
		Packages: []pricingPackageEntity{
			{ID: 1, Name: "1元预算", Mode: "amount", PriceCents: 100},
			{ID: 2, Name: "1度电", Mode: "energy", KWh: 1, PriceCents: 110},
			{ID: 3, Name: "1分钟联调", Mode: "duration", Minutes: 1, PriceCents: 1},
			{ID: 4, Name: "60分钟", Mode: "duration", Minutes: 60, PriceCents: 100},
		},
		Policy: pricingPolicyEntity{
			FreeMinutes:     0,
			MinElectricCent: 0,
			MaxMinutes:      600,
			ChannelBP:       10000,
			LossRateBP:      0,
		},
		Card: pricingCardEntity{
			PackageID:  4,
			MaxMinutes: 600,
		},
		Display: pricingDisplayEntity{
			ShowEnergy:     true,
			ShowPower:      true,
			ShowTariff:     true,
			ShowFeeSplit:   true,
			FeeSplitInline: true,
			ShowFeeOnEnd:   true,
			ShowMethod:     true,
			ShowRule:       true,
		},
	}
}

func (c *apiClient) call(ctx context.Context, method, path string, body any, dst any) error {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("编码请求 %s %s 失败: %w", method, path, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("构造请求 %s %s 失败: %w", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("调用 %s %s 失败: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, responseReadLimit))
	if err != nil {
		return fmt.Errorf("读取响应 %s %s 失败: %w", method, path, err)
	}
	var env apiEnvelopeReply
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("%s %s HTTP %d 返回非 JSON: %w", method, path, resp.StatusCode, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || env.Code != 0 {
		return fmt.Errorf("%s %s 失败 (http=%d code=%d): %s", method, path, resp.StatusCode, env.Code, strings.TrimSpace(string(raw)))
	}
	if dst != nil && len(env.Data) > 0 && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, dst); err != nil {
			return fmt.Errorf("解析 %s %s 响应 data 失败: %w", method, path, err)
		}
	}
	return nil
}
