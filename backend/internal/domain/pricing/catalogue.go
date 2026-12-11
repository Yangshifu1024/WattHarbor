package pricing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/domain/device"
	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

var (
	// ErrActiveRuleMissing 表示未找到生效的计费规则。
	ErrActiveRuleMissing = errors.New("计费规则未找到")
	// ErrActiveRuleInvalid 表示已配置规则 JSON 非法。
	ErrActiveRuleInvalid = errors.New("计费规则无效")

	// ErrCheckoutNotFound 表示端口不存在。
	ErrCheckoutNotFound = errors.New("端口不存在")
	// ErrCheckoutGateway 表示扫码网关不可用。
	ErrCheckoutGateway = errors.New("扫码服务不可用")
	// ErrCheckoutPaused 表示设备已暂停服务。
	ErrCheckoutPaused = errors.New("设备已暂停服务，请选择其他设备")
	// ErrCheckoutPort 表示端口不可用。
	ErrCheckoutPort = errors.New("端口不可用")
	// ErrCheckoutPricing 表示当前无有效计价方案。
	ErrCheckoutPricing = errors.New("当前无有效计价方案")
	// ErrCheckoutOffer 表示选定充电方案已下架。
	ErrCheckoutOffer = errors.New("充电方案已下架")
	// ErrCheckoutEstimate 表示计价快照无效。
	ErrCheckoutEstimate = errors.New("计价快照无效")
)

// ActiveRule 表示从数据库解析并验证通过的在售规则实体。
type ActiveRule struct {
	ID      uint64
	Device  string
	Version uint32
	Channel string
	Scheme  Scheme
}

// Estimate 表示下单/刷卡冻结时写入订单的预估金额与设备下发参数。
type Estimate struct {
	EstimatedKWh     string `json:"estimated_kwh"`
	EstimatedMinutes uint16 `json:"estimated_minutes"`
	Mode             Mode   `json:"mode"`
	ElectricCents    int64  `json:"electric_cents"`
	ServiceCents     int64  `json:"service_cents"`
	TotalCents       int64  `json:"total_cents"`
	PrepaidCents     int64  `json:"prepaid_cents"`
	ChargeMode       uint8  `json:"charge_mode"`
	ChargeQuantity   uint16 `json:"charge_quantity"`
}

// CheckoutQuote 表示用户扫码确认下单时的完整快照与端口上下文。
type CheckoutQuote struct {
	Port     device.DiscoveryPort
	Station  uint64
	RuleID   uint64
	Version  uint32
	Offer    Offer
	Estimate Estimate
	Snapshot json.RawMessage
}

// CardQuote 表示离线/在线刷卡首单冻结所需的费率快照及包信息。
type CardQuote struct {
	RuleID     uint64
	Version    uint32
	Package    Package
	MaxMinutes uint16
	Snapshot   json.RawMessage
}

type frozenSpec struct {
	Scheme           *Scheme       `json:"scheme"`
	Mode             Mode          `json:"mode"`
	Electric         *ElectricLine `json:"electric,omitempty"`
	FreeMinutes      int32         `json:"free_minutes,omitempty"`
	MinElectricCents int64         `json:"min_electric_cents,omitempty"`
	TimeCharge       TimeCharge    `json:"time_charge"`
	CardMaxMinutes   uint16        `json:"card_max_minutes"`
	Display          *Display      `json:"display"`
}

type frozenRule struct {
	RuleID    uint64     `json:"rule_id"`
	StationID uint64     `json:"station_id"`
	DeviceID  string     `json:"device_id,omitempty"`
	Version   uint32     `json:"version"`
	Spec      frozenSpec `json:"spec"`
	Channel   string     `json:"channel,omitempty"`
}

func buildFrozenSpec(scheme *Scheme, mode string) (frozenSpec, error) {
	spec := frozenSpec{
		Mode:           ModeInvalid,
		Scheme:         scheme,
		Display:        &scheme.Display,
		CardMaxMinutes: scheme.Card.MaxMinutes,
		TimeCharge:     scheme.Stop,
	}
	switch mode {
	case "duration":
		spec.Mode = ModeDeviceDuration
	case "energy":
		spec.Mode = ModeDeviceEnergy
	case "amount":
		if scheme.Amount == nil {
			return frozenSpec{}, ErrCheckoutEstimate
		}
		basis, ok := scheme.Amount.Algorithm.ServerBasis()
		if !ok {
			return frozenSpec{}, ErrCheckoutEstimate
		}
		spec.Mode = scheme.Amount.Algorithm
		spec.Electric = &ElectricLine{
			Basis:   basis,
			Periods: scheme.Amount.Periods,
		}
		spec.FreeMinutes = scheme.Policy.FreeMinutes
		spec.MinElectricCents = scheme.Policy.MinElectricCents
		spec.TimeCharge = TimeCharge{
			StopWhenFull: scheme.Stop.StopWhenFull,
			MaxMinutes:   scheme.Policy.MaxMinutes,
		}
	default:
		return frozenSpec{}, ErrCheckoutEstimate
	}
	return spec, nil
}

// FirstPackageSpec 返回保存至 `pricing_rule.spec_json` 与 `pricing_template.spec_json` 的标准 JSON 串。
func FirstPackageSpec(scheme *Scheme) (string, error) {
	if len(scheme.Packages) == 0 {
		return "", ErrCheckoutEstimate
	}
	spec, err := buildFrozenSpec(scheme, scheme.Packages[0].Mode)
	if err != nil {
		return "", err
	}
	return GoJSON(spec)
}

func (r *ActiveRule) freeze(offer Offer) (frozenRule, Estimate, error) {
	if !offer.Valid() {
		return frozenRule{}, Estimate{}, ErrCheckoutEstimate
	}
	spec, err := buildFrozenSpec(&r.Scheme, offer.Mode)
	if err != nil {
		return frozenRule{}, Estimate{}, err
	}
	var mins uint16
	var cMode uint8
	var qty uint16
	switch offer.Mode {
	case "duration":
		mins, cMode, qty = offer.DurationMinutes, 0, offer.DurationMinutes
	case "energy":
		mins, cMode, qty = 0, 1, uint16(offer.EnergyWh)
	case "amount":
		mins, cMode, qty = r.Scheme.Policy.MaxMinutes, 4, r.Scheme.Policy.MaxMinutes
	default:
		return frozenRule{}, Estimate{}, ErrCheckoutEstimate
	}
	est := Estimate{
		Mode:             spec.Mode,
		EstimatedKWh:     "0.000",
		EstimatedMinutes: mins,
		TotalCents:       offer.PriceCents,
		PrepaidCents:     offer.PriceCents,
		ChargeMode:       cMode,
		ChargeQuantity:   qty,
	}
	return frozenRule{
		RuleID:    r.ID,
		StationID: offer.StationID,
		DeviceID:  r.Device,
		Version:   r.Version,
		Spec:      spec,
		Channel:   r.Channel,
	}, est, nil
}

type activeRuleRowEntity struct {
	ID       uint64  `db:"id"`
	DeviceID *string `db:"device_id"`
	Version  uint32  `db:"version"`
	Channel  string  `db:"channel"`
	SpecJSON string  `db:"spec_json"`
}

// TableName 指定 activeRuleRowEntity 对应的数据库表名。
func (activeRuleRowEntity) TableName() string { return "pricing_rule" }

func parseActiveRuleRow(id uint64, dev string, version uint32, channel string, rawSpec []byte) (*ActiveRule, error) {
	var envelope struct {
		Scheme *Scheme `json:"scheme"`
	}
	if err := json.Unmarshal(rawSpec, &envelope); err != nil || envelope.Scheme == nil {
		return nil, ErrActiveRuleInvalid
	}
	scheme := *envelope.Scheme
	if err := scheme.ValidateInput(); err != nil {
		return nil, ErrActiveRuleInvalid
	}
	scheme.Normalize()
	return &ActiveRule{
		ID:      id,
		Device:  dev,
		Version: version,
		Channel: channel,
		Scheme:  scheme,
	}, nil
}

// LoadActiveRule 查询指定站点/设备在当前 UTC 时刻生效的最新计费规则（设备覆盖优先于站点默认）。
func LoadActiveRule(ctx context.Context, sqlDB *sql.DB, stationID uint64, deviceID string) (*ActiveRule, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	return LoadActiveRuleCtx(ctx, stationID, deviceID)
}

// LoadActiveRuleCtx 在上下文携带的 Laravel DB/事务中查询当前 UTC 时刻生效的最新计费规则。
func LoadActiveRuleCtx(ctx context.Context, stationID uint64, deviceID string) (*ActiveRule, error) {
	if stationID == 0 || stationID > 1<<63-1 {
		return nil, ErrActiveRuleMissing
	}
	nowParam := dbtime.FormatMySQLParam(dbtime.UTCMillis(time.Now()))
	row, err := db.Table("pricing_rule as r").
		SelectRaw("r.id, r.device_id, r.version, CAST(r.channel AS CHAR) AS channel, r.spec_json").
		Join("station as s", "s.id", "=", "r.station_id").
		WhereEq("r.station_id", stationID).
		WhereEq("s.status", "active").
		WhereNull("s.deleted_at").
		WhereEq("r.status", "active").
		WhereNull("r.deleted_at").
		When(deviceID != "", func(q *db.Query) *db.Query {
			return q.WhereGroup(func(gq *db.Query) *db.Query {
				return gq.WhereEq("r.device_id", deviceID).OrWhere("r.device_id", "=", nil)
			})
		}).
		When(deviceID == "", func(q *db.Query) *db.Query {
			return q.WhereNull("r.device_id")
		}).
		WhereGroup(func(q *db.Query) *db.Query {
			return q.WhereNull("r.effective_from").OrWhere("r.effective_from", "<=", nowParam)
		}).
		WhereGroup(func(q *db.Query) *db.Query {
			return q.WhereNull("r.effective_to").OrWhere("r.effective_to", ">", nowParam)
		}).
		OrderByRaw("r.device_id IS NULL").
		OrderByDesc("r.version").
		OrderByDesc("r.id").
		First[activeRuleRowEntity](ctx)
	if db.IsNotFound(err) {
		return nil, ErrActiveRuleMissing
	}
	if err != nil {
		return nil, err
	}
	dev := ""
	if row.DeviceID != nil {
		dev = *row.DeviceID
	}
	return parseActiveRuleRow(row.ID, dev, row.Version, row.Channel, []byte(row.SpecJSON))
}

// CheckoutScanOffer 解析扫码端口并冻结选定套餐的计价快照供支付下单使用。
func CheckoutScanOffer(ctx context.Context, sqlDB *sql.DB, gw *serviceclient.Client, portCode string, offerID uint64, at time.Time) (*CheckoutQuote, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	scan, err := device.LookupScan(ctx, sqlDB, gw, portCode)
	if errors.Is(err, device.ErrScanNotFound) {
		return nil, ErrCheckoutNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCheckoutGateway, err)
	}
	if scan.DeviceStatus != "enabled" {
		return nil, ErrCheckoutPaused
	}
	if scan.Kind != "port" || scan.Port == nil ||
		!scan.Port.Available || scan.StationID == 0 ||
		scan.Port.PortID == "" || scan.Port.DeviceID != scan.DeviceID || scan.Port.PortNo == 0 {
		return nil, ErrCheckoutPort
	}
	rule, err := LoadActiveRuleCtx(ctx, scan.StationID, scan.DeviceID)
	if errors.Is(err, ErrActiveRuleMissing) || errors.Is(err, ErrActiveRuleInvalid) {
		return nil, ErrCheckoutPricing
	}
	if err != nil {
		return nil, err
	}
	offers, err := rule.Scheme.Offers(rule.ID, scan.StationID, rule.Device)
	if err != nil {
		return nil, ErrCheckoutEstimate
	}
	var matched *Offer
	for i := range offers {
		if offers[i].ID == offerID {
			matched = &offers[i]
			break
		}
	}
	if matched == nil {
		return nil, ErrCheckoutOffer
	}
	if err := CheckDeviceAdapterCtx(ctx, scan.StationID, scan.DeviceID); err != nil {
		return nil, err
	}
	frozen, est, err := rule.freeze(*matched)
	if err != nil {
		return nil, err
	}
	snapBytes, err := json.Marshal(map[string]any{
		"rule":        frozen,
		"estimate":    est,
		"offer":       matched,
		"computed_at": at.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return nil, ErrCheckoutEstimate
	}
	return &CheckoutQuote{
		Port:     *scan.Port,
		Station:  scan.StationID,
		RuleID:   rule.ID,
		Version:  rule.Version,
		Offer:    *matched,
		Estimate: est,
		Snapshot: snapBytes,
	}, nil
}

// CardCheckoutQuote 生成在线刷卡使用的时长套餐冻结报价。
func CardCheckoutQuote(ctx context.Context, sqlDB *sql.DB, stationID uint64, deviceID string) (*CardQuote, error) {
	if !mysql.HasDB(ctx) && sqlDB != nil {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, err
		}
	}
	rule, err := LoadActiveRuleCtx(ctx, stationID, deviceID)
	if errors.Is(err, ErrActiveRuleMissing) || errors.Is(err, ErrActiveRuleInvalid) {
		return nil, ErrCheckoutPricing
	}
	if err != nil {
		return nil, err
	}
	pkgID := rule.Scheme.Card.PackageID
	offers, err := rule.Scheme.Offers(rule.ID, stationID, rule.Device)
	if err != nil {
		return nil, ErrCheckoutEstimate
	}
	var matched *Offer
	for i := range offers {
		if offers[i].PackageID == pkgID && offers[i].Mode == "duration" {
			matched = &offers[i]
			break
		}
	}
	if matched == nil {
		return nil, ErrCheckoutOffer
	}
	matched.ServerDuration = true
	maxMins := rule.Scheme.Card.MaxMinutes
	frozen, est, err := rule.freeze(*matched)
	if err != nil {
		return nil, err
	}
	est.ChargeMode = 4
	est.ChargeQuantity = maxMins
	snapBytes, err := json.Marshal(map[string]any{
		"rule":     frozen,
		"offer":    matched,
		"estimate": est,
	})
	if err != nil {
		return nil, ErrCheckoutEstimate
	}
	var pkg Package
	for _, p := range rule.Scheme.Packages {
		if p.ID == pkgID {
			pkg = p
			break
		}
	}
	return &CardQuote{
		RuleID:     rule.ID,
		Version:    rule.Version,
		Package:    pkg,
		MaxMinutes: maxMins,
		Snapshot:   snapBytes,
	}, nil
}

// CheckDeviceAdapter 读取设备保存的通信协议并校验其能力受支持。
func CheckDeviceAdapter(ctx context.Context, sqlDB *sql.DB, stationID uint64, deviceID string) error {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return err
		}
	}
	return CheckDeviceAdapterCtx(ctx, stationID, deviceID)
}

// CheckDeviceAdapterCtx 在上下文携带的 Laravel DB/事务中读取设备协议并校验其能力受支持。
func CheckDeviceAdapterCtx(ctx context.Context, stationID uint64, deviceID string) error {
	adapter, err := db.Table("device_meta").
		WhereEq("live_device_id", deviceID).
		WhereEq("station_id", stationID).
		Value[string](ctx, "protocol_adapter")
	if db.IsNotFound(err) {
		return errors.New("record not found")
	}
	if err != nil {
		return errors.New("设备协议暂不可读取")
	}
	_, err = ProtocolCapabilitiesForAdapter(adapter)
	return err
}
