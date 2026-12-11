// Package pricing 提供充电子订单的套餐校验、北京时间分段/功率档位计费引擎、预算触顶、截断、展示及后台预览计算。
package pricing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// MaxRateCents 单项费率及套餐金额安全上限（分）。
const MaxRateCents int64 = 1_000_000

// MaxSessionSamples 单笔会话心跳分段上限，对齐设备端周期采样与自动停机限制。
const MaxSessionSamples = 80_640

var (
	// ErrInvalid 表示冻结或提交的计费配置非法。
	ErrInvalid = errors.New("冻结计价配置无效")
	// ErrMeter 表示实测计量样本连续性或跨费率边界证据缺失，需人工核实。
	ErrMeter = errors.New("实测计量需要核实")
)

// GoZeroTime 返回历史 Go 零值时刻（0001-01-01T00:00:00Z），用于校验缺失起止时间。
func GoZeroTime() time.Time {
	return time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
}

// Mode 表示计费模式枚举。
type Mode string

const (
	ModeInvalid             Mode = ""
	ModeServerRealtimePower Mode = "server_realtime_power"
	ModeServerMaxPower      Mode = "server_max_power"
	ModeServerEnergy        Mode = "server_energy"
	ModeDeviceDuration      Mode = "device_duration"
	ModeDeviceEnergy        Mode = "device_energy"
	ModeDevicePower         Mode = "device_power"
)

// KnownMode 判断字符串是否为已支持的计费方式编码。
func KnownMode(code string) bool {
	switch Mode(code) {
	case ModeServerRealtimePower, ModeServerMaxPower, ModeServerEnergy,
		ModeDeviceDuration, ModeDeviceEnergy, ModeDevicePower:
		return true
	default:
		return false
	}
}

// ServerBasis 返回服务端计量模式对应的费率基准标识。
func (m Mode) ServerBasis() (string, bool) {
	switch m {
	case ModeServerRealtimePower:
		return "realtime_power", true
	case ModeServerMaxPower:
		return "max_power", true
	case ModeServerEnergy:
		return "energy", true
	default:
		return "", false
	}
}

// Fee 表示单次计价拆分结果（整数分，电费与服务费之和等于总费用）。
type Fee struct {
	Basis         string           `json:"basis"`
	ElectricCents int64            `json:"electric_cents"`
	ServiceCents  int64            `json:"service_cents"`
	TotalCents    int64            `json:"total_cents"`
	BillableWh    uint64           `json:"billable_wh"`
	Fragments     []map[string]any `json:"fragments,omitempty"`
}

// SplitFee 校验非负电费与服务费并合成总费用。
func SplitFee(electricCents, serviceCents int64) (Fee, error) {
	if electricCents < 0 || serviceCents < 0 || electricCents > math.MaxInt64-serviceCents {
		return Fee{}, ErrInvalid
	}
	return Fee{
		ElectricCents: electricCents,
		ServiceCents:  serviceCents,
		TotalCents:    electricCents + serviceCents,
	}, nil
}

// Cap 将总费用封顶到 limit 分并按比例重算电费、保留服务费差额。
func (f Fee) Cap(limit int64) (Fee, error) {
	if f.TotalCents <= limit {
		return f, nil
	}
	if f.TotalCents <= 0 || limit < 0 {
		return Fee{}, ErrInvalid
	}
	electric := int64((float64(f.ElectricCents) * float64(limit)) / float64(f.TotalCents))
	// 使用高精度整数比避免浮点误差：
	if f.ElectricCents <= 1_000_000_000 && limit <= 1_000_000_000 {
		electric = (f.ElectricCents * limit) / f.TotalCents
	}
	return SplitFee(electric, limit-electric)
}

// MeterSegment 表示单段累计电量与功率采样区间。
type MeterSegment struct {
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at"`
	EnergyWh  uint32    `json:"energy_wh"`
	PeakW     uint32    `json:"peak_w"`
	PowerW    *uint32   `json:"power_w,omitempty"`
}

// Meter 表示一次充电会话的实际计量读数及分段样本。
type Meter struct {
	ReviewRequired bool           `json:"review_required,omitempty"`
	StartedAt      time.Time      `json:"started_at"`
	EndedAt        time.Time      `json:"ended_at"`
	ChargedWh      uint32         `json:"charged_wh"`
	ChargedSeconds uint32         `json:"charged_seconds"`
	Segments       []MeterSegment `json:"segments,omitempty"`
}

// ProtocolCapabilities 描述设备通信协议在计费与在线卡场景中的静态能力。
type ProtocolCapabilities struct {
	ReportsEnergy         bool   `json:"reports_energy"`
	ReportsSegmentedPower bool   `json:"reports_segmented_power"`
	StopWhenFull          bool   `json:"stop_when_full"`
	MaxMinutes            uint16 `json:"max_minutes"`
	Duration              bool   `json:"duration"`
	Energy                bool   `json:"energy"`
	OnlineCard            bool   `json:"online_card"`
}

// ProtocolCapabilitiesForAdapter 根据设备协议标识返回支持的能力集合。
func ProtocolCapabilitiesForAdapter(adapter string) (ProtocolCapabilities, error) {
	if adapter != "dc589" {
		return ProtocolCapabilities{}, fmt.Errorf("不支持的设备协议：%s", adapter)
	}
	return ProtocolCapabilities{
		ReportsEnergy:         true,
		ReportsSegmentedPower: true,
		StopWhenFull:          true,
		MaxMinutes:            4320,
		Duration:              true,
		Energy:                true,
		OnlineCard:            true,
	}, nil
}

// GoJSON 使用 Go 标准 HTML 转义及 U+2028/U+2029 转义序列化对象，保持发布幂等指纹与既有实现完全一致。
func GoJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	s := string(out)
	s = stringsReplaceParagraphSeparators(s)
	return s, nil
}

func stringsReplaceParagraphSeparators(s string) string {
	var b bytes.Buffer
	for _, r := range s {
		switch r {
		case '\u2028':
			b.WriteString(`\u2028`)
		case '\u2029':
			b.WriteString(`\u2029`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Offer 表示展示给用户的单个可购买套餐。
type Offer struct {
	ServerDuration    bool   `json:"server_duration,omitempty"`
	PackageID         uint64 `json:"package_id,omitempty"`
	PurchaseCount     uint16 `json:"purchase_count,omitempty"`
	EnergyWh          uint32 `json:"energy_wh,omitempty"`
	MaxMinutes        uint16 `json:"max_minutes,omitempty"`
	DeviceID          string `json:"device_id,omitempty"`
	ID                uint64 `json:"id"`
	StationID         uint64 `json:"station_id"`
	Name              string `json:"name"`
	Mode              string `json:"mode"`
	PriceCents        int64  `json:"price_cents"`
	InsuranceFeeCents int64  `json:"insurance_fee_cents,omitempty"`
	DurationMinutes   uint16 `json:"duration_minutes"`
}

// Valid 校验单笔订单/报价套餐的基本参数合法性。
func (o Offer) Valid() bool {
	if o.ServerDuration && o.Mode != "duration" {
		return false
	}
	if o.InsuranceFeeCents < 0 || o.InsuranceFeeCents > MaxRateCents {
		return false
	}
	cnt := max(int64(o.PurchaseCount), 1)
	if o.ID == 0 || o.StationID == 0 || o.Name == "" || o.PriceCents < 1 || o.PriceCents > MaxRateCents*cnt {
		return false
	}
	switch o.Mode {
	case "amount":
		return o.DurationMinutes == 0 && o.EnergyWh == 0
	case "duration":
		return o.DurationMinutes >= 1 && o.DurationMinutes <= 4320 && o.EnergyWh == 0
	case "energy":
		return o.DurationMinutes == 0 && o.EnergyWh >= 1000 && o.EnergyWh <= 65_000 && o.EnergyWh%1000 == 0
	default:
		return false
	}
}

// Rule 表示冻结至订单中的计费规则快照元数据。
type Rule struct {
	RuleID    uint64   `json:"rule_id"`
	StationID uint64   `json:"station_id"`
	Version   uint32   `json:"version"`
	Spec      RuleSpec `json:"spec"`
}

// ElectricLine 表示金额计费下的时段/费率折算明细。
type ElectricLine struct {
	Basis   string   `json:"basis"`
	Periods []Period `json:"periods"`
}

// TimeCharge 表示设备满充或最长时长停机参数。
type TimeCharge struct {
	StopWhenFull        bool   `json:"stop_when_full"`
	MaxMinutes          uint16 `json:"max_minutes,omitempty"`
	FloatPowerDeciWatts uint16 `json:"float_power_deci_watts,omitempty"`
	FloatSeconds        uint16 `json:"float_seconds,omitempty"`
}

// RuleSpec 描述写入 `pricing_rule.spec_json` 或订单冻结快照的规则主体。
type RuleSpec struct {
	Mode             Mode          `json:"mode"`
	Scheme           *Scheme       `json:"scheme,omitempty"`
	TimeCharge       *TimeCharge   `json:"time_charge,omitempty"`
	Electric         *ElectricLine `json:"electric,omitempty"`
	FreeMinutes      int32         `json:"free_minutes,omitempty"`
	MinElectricCents int64         `json:"min_electric_cents,omitempty"`
}

// Tier 表示功率计费下的单档上限瓦数及每小时电费/服务费。
type Tier struct {
	MaxWatts      uint32 `json:"max_watts"`
	ElectricCents int64  `json:"electric_cents"`
	ServiceCents  int64  `json:"service_cents,omitempty"`
}

// Period 表示北京时间当日截止分钟（1..=1440）的时段资费。
type Period struct {
	ServiceCents  int64  `json:"service_cents,omitempty"`
	EndMinute     uint16 `json:"end_minute"`
	ElectricCents int64  `json:"electric_cents,omitempty"`
	Tiers         []Tier `json:"tiers,omitempty"`
}

// Amount 表示按金额模式下的算法与 24 小时时段表。
type Amount struct {
	Algorithm Mode     `json:"algorithm"`
	Periods   []Period `json:"periods"`
}

// Energy 表示按度套餐下的固定电费与服务费单价（分/度）。
type Energy struct {
	ElectricCents int64 `json:"electric_cents"`
	ServiceCents  int64 `json:"service_cents"`
}

// AmountPolicy 表示金额计费下的免费时长、最低电费、上限时长及系数策略。
type AmountPolicy struct {
	FreeMinutes      int32  `json:"free_minutes"`
	MinElectricCents int64  `json:"min_electric_cents"`
	MaxMinutes       uint16 `json:"max_minutes"`
	LossRateBP       int32  `json:"loss_rate_bp"`
	ChannelBP        int32  `json:"channel_bp"`
}

// CardPolicy 表示刷卡默认时长套餐与累计充电时长上限。
type CardPolicy struct {
	PackageID  uint64 `json:"package_id"`
	MaxMinutes uint16 `json:"max_minutes"`
}

// Display 控制用户端费率与结算细节展示开关。
type Display struct {
	ShowEnergy   bool `json:"show_energy"`
	ShowPower    bool `json:"show_power"`
	ShowTariff   bool `json:"show_tariff"`
	ShowFeeSplit bool `json:"show_fee_split"`
	FeeSplitInl  bool `json:"fee_split_inline"`
	ShowFeeOnEnd bool `json:"show_fee_on_end"`
	ShowMethod   bool `json:"show_method"`
	ShowRule     bool `json:"show_rule"`
	HideUnit     bool `json:"hide_unit"`
}

// CardDuration 返回适合在线刷卡的固定时长（分钟）与费用（分）；非有效时长套餐返回 false。
func (p Package) CardDuration() (uint16, int64, bool) {
	if p.Mode == "duration" && p.Minutes > 0 && p.PriceCents > 0 {
		return p.Minutes, p.PriceCents, true
	}
	return 0, 0, false
}

// Package 表示计费方案中的单一可购买套餐定义。
type Package struct {
	ID                uint64 `json:"id"`
	Name              string `json:"name"`
	Mode              string `json:"mode"`
	PriceCents        int64  `json:"price_cents"`
	InsuranceFeeCents int64  `json:"insurance_fee_cents,omitempty"`
	Minutes           uint16 `json:"minutes,omitempty"`
	KWh               uint16 `json:"kwh,omitempty"`
}

// Scheme 表示运营保存并发布到站点/设备的完整计费方案。
type Scheme struct {
	Name     string       `json:"name"`
	Remark   string       `json:"remark"`
	Amount   *Amount      `json:"amount,omitempty"`
	Energy   *Energy      `json:"energy,omitempty"`
	Packages []Package    `json:"packages"`
	Policy   AmountPolicy `json:"policy"`
	Stop     TimeCharge   `json:"stop"`
	Card     CardPolicy   `json:"card"`
	Display  Display      `json:"display"`
}

func minutesOrDefault(val uint16) uint16 {
	if val == 0 {
		return 600
	}
	return val
}

// Normalize 规范化方案默认时长上限与 100% 渠道系数。
func (s *Scheme) Normalize() {
	s.Policy.MaxMinutes = minutesOrDefault(s.Policy.MaxMinutes)
	s.Card.MaxMinutes = minutesOrDefault(s.Card.MaxMinutes)
	if s.Policy.ChannelBP == 0 {
		s.Policy.ChannelBP = 10_000
	}
}

// ValidateInput 对完整方案执行保存/发布前业务规则校验，并返回面向操作员的中文提示。
func (s *Scheme) ValidateInput() error {
	maximum := minutesOrDefault(s.Policy.MaxMinutes)
	cardMax := minutesOrDefault(s.Card.MaxMinutes)
	nameRunes := len([]rune(s.Name))
	if nameRunes < 1 || nameRunes > 64 || len([]rune(s.Remark)) > 255 {
		return errors.New("请填写方案名称（最多64字）及有效说明")
	}
	if len(s.Packages) < 1 || len(s.Packages) > 99 {
		return errors.New("请配置1～99个支付套餐")
	}
	if maximum < 60 || maximum > 4320 || cardMax < 60 || cardMax > 4320 {
		return errors.New("金额与刷卡时长上限须为1～72小时")
	}
	if s.Policy.FreeMinutes < 0 || s.Policy.FreeMinutes > int32(maximum) ||
		s.Policy.MinElectricCents < 0 || s.Policy.MinElectricCents > MaxRateCents {
		return errors.New("免费时长或最低电费无效")
	}
	if s.Policy.LossRateBP != 0 || (s.Policy.ChannelBP != 0 && s.Policy.ChannelBP != 10_000) {
		return errors.New("损耗与渠道系数组合规则尚未确认，当前请关闭损耗并使用1倍系数")
	}
	if s.Amount != nil {
		if _, ok := s.Amount.Algorithm.ServerBasis(); !ok {
			return errors.New("金额模式须选择最大功率、实时功率或电量算法")
		}
		if err := ValidateAmount(*s.Amount, s.Policy); err != nil {
			return errors.New("请完整填写全天时段及电费、服务费，功率档位须递增")
		}
	}
	if s.Energy != nil {
		if s.Energy.ElectricCents < 0 || s.Energy.ElectricCents > MaxRateCents ||
			s.Energy.ServiceCents < 0 || s.Energy.ServiceCents > MaxRateCents ||
			s.Energy.ElectricCents+s.Energy.ServiceCents == 0 {
			return errors.New("请填写设备电量的固定电费与服务费单价")
		}
	}

	seenIDs := make(map[uint64]struct{}, len(s.Packages))
	hasAmount := false
	hasEnergy := false
	hasCard := s.Card.PackageID == 0

	for _, pkg := range s.Packages {
		if pkg.ID < 1 || pkg.ID > 99 {
			return errors.New("套餐编号须唯一（1～99），名称不能为空")
		}
		if _, dup := seenIDs[pkg.ID]; dup {
			return errors.New("套餐编号须唯一（1～99），名称不能为空")
		}
		seenIDs[pkg.ID] = struct{}{}
		pkgRunes := len([]rune(pkg.Name))
		if pkgRunes < 1 || pkgRunes > 64 {
			return errors.New("套餐编号须唯一（1～99），名称不能为空")
		}
		if pkg.InsuranceFeeCents < 0 || pkg.InsuranceFeeCents > MaxRateCents {
			return errors.New("套餐充电保费须为0～10000元")
		}
		switch pkg.Mode {
		case "amount":
			hasAmount = true
			if s.Amount == nil || pkg.Minutes != 0 || pkg.KWh != 0 ||
				pkg.PriceCents < s.Policy.MinElectricCents ||
				pkg.PriceCents < 1 || pkg.PriceCents > MaxRateCents {
				return errors.New("金额套餐须绑定金额算法，价格不能低于最低电费")
			}
		case "duration":
			if pkg.Minutes < 1 || pkg.Minutes > 4320 || pkg.KWh != 0 ||
				pkg.PriceCents < 1 || pkg.PriceCents > MaxRateCents {
				return errors.New("时长套餐须填写价格与1～4320分钟")
			}
			if s.Card.PackageID == pkg.ID {
				hasCard = true
				if pkg.Minutes > cardMax {
					return errors.New("刷卡套餐不能超过累计上限")
				}
			}
		case "energy":
			hasEnergy = true
			if s.Energy == nil || pkg.KWh < 1 || pkg.KWh > 65 || pkg.Minutes != 0 {
				return errors.New("电量套餐须为1～65整数度并配置固定单价")
			}
			expected := int64(pkg.KWh) * (s.Energy.ElectricCents + s.Energy.ServiceCents)
			if pkg.PriceCents != expected || pkg.PriceCents > MaxRateCents {
				return errors.New("电量套餐价格必须由度数及电费、服务费自动计算")
			}
		default:
			return errors.New("套餐仅支持金额、时长、电量")
		}
	}
	if (s.Amount != nil && !hasAmount) || (s.Energy != nil && !hasEnergy) {
		return errors.New("已启用的模式必须配置支付套餐")
	}
	if !hasCard {
		return errors.New("刷卡须明确选择一个已有时长套餐")
	}
	return nil
}

// Offers 将方案下的套餐展开为供展示和下单的 Offer 列表。
func (s *Scheme) Offers(ruleID, stationID uint64, deviceID string) ([]Offer, error) {
	out := make([]Offer, 0, len(s.Packages))
	for _, pkg := range s.Packages {
		offerID := ruleID*100 + pkg.ID
		out = append(out, Offer{
			ID:                offerID,
			PackageID:         pkg.ID,
			StationID:         stationID,
			DeviceID:          deviceID,
			Name:              pkg.Name,
			Mode:              pkg.Mode,
			PriceCents:        pkg.PriceCents,
			InsuranceFeeCents: pkg.InsuranceFeeCents,
			DurationMinutes:   pkg.Minutes,
			EnergyWh:          uint32(pkg.KWh) * 1000,
			MaxMinutes:        minutesOrDefault(s.Policy.MaxMinutes),
		})
	}
	return out, nil
}
