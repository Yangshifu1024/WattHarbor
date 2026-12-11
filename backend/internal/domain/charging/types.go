// Package charging 实现充电订单的启停授权、过程曲线、自动停机、实测分段还原、入账计费与计量双签核实。
package charging

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/pricing"
)

const (
	// MaxPageSamples 单页最大设备采样行数。
	MaxPageSamples = 10_080
	// MaxSessionSamples 单笔会话累计最大设备采样行数（对齐 8 * 10,080 与自动停机扫描预算）。
	MaxSessionSamples = 80_640
	// maxQueryPoints 过程/曲线查询最大点数。
	maxQueryPoints = 2000
	clockSkew      = 5 * time.Second
	powerWindow    = time.Minute
)

var (
	// ErrConflict 表示启停或计费状态冲突、重放 payload 不一致或约束违例。
	ErrConflict = errors.New("充电订单或计费凭证冲突")
)

// Reading 表示心跳报文中的单个充电中端口读数（PascalCase 兼容现有 Gateway 事件载荷）。
type Reading struct {
	Port           uint8  `json:"Port"`
	ChargedSeconds uint32 `json:"ChargedSeconds"`
	ChargedMWh     uint32 `json:"ChargedMWh"`
	PowerDeciWatts uint32 `json:"PowerDeciWatts"`
}

func (r Reading) watts() uint32 {
	return r.PowerDeciWatts/10 + b2u32(r.PowerDeciWatts%10 >= 5)
}

func b2u32(v bool) uint32 {
	if v {
		return 1
	}
	return 0
}

// Event 表示从 Gateway 拉取的 PascalCase 设备事件载荷（心跳或结束帧）。
type Event struct {
	DeviceID       string    `json:"DeviceID"`
	Port           uint8     `json:"Port"`
	OrderNumber    string    `json:"OrderNumber"`
	EnergyWh       uint32    `json:"EnergyMilliKWh"`
	ChargedSeconds uint32    `json:"ChargedSeconds"`
	StopReason     uint8     `json:"StopReason"`
	ConsumerType   uint8     `json:"ConsumerType"`
	StartedAt      time.Time `json:"StartedAt"`
	EndedAt        time.Time `json:"EndedAt"`
	ReceivedAt     time.Time `json:"ReceivedAt"`
	Type           string    `json:"Type"`
	ChargingPorts  []Reading `json:"ChargingPorts"`
}

// HeartbeatAt 仅当事件为心跳时返回其网关接收时刻（非零时刻）。
func (e *Event) HeartbeatAt() (time.Time, bool) {
	if e.Type != "heartbeat" {
		return time.Time{}, false
	}
	return e.ReceivedAt.UTC(), true
}

// HasPower 检查目标端口在本次心跳是否有功率（>0 返回 true，==0 返回 false，未上报返回 ok=false）。
func (e *Event) HasPower(port uint8) (has bool, ok bool) {
	for _, r := range e.ChargingPorts {
		if r.Port == port {
			return r.PowerDeciWatts > 0, true
		}
	}
	return false, false
}

// StartReply 描述设备启动指令的持久化回执载荷。
type StartReply struct {
	CommandID     string    `json:"command_id"`
	ChargeOrderID uint64    `json:"charge_order_id"`
	OrderNo       string    `json:"order_no"`
	DeviceID      string    `json:"device_id"`
	PortNo        uint8     `json:"port_no"`
	PortID        uint64    `json:"port_id"`
	Success       bool      `json:"success"`
	ResultCode    uint8     `json:"result_code"`
	OccurredAt    time.Time `json:"occurred_at"`
}

// ValidRequest 校验启动回执基础字段与路径订单号一致且 command_id 为标准 UUID。
func (r *StartReply) ValidRequest(pathOrderNo string) bool {
	if r.OrderNo != pathOrderNo ||
		len(r.OrderNo) == 0 ||
		len([]rune(r.OrderNo)) > 64 ||
		len(r.DeviceID) == 0 ||
		len([]rune(r.DeviceID)) > 64 ||
		r.ChargeOrderID == 0 ||
		r.PortNo == 0 ||
		r.PortID == 0 ||
		r.OccurredAt.IsZero() ||
		r.OccurredAt.UTC().Equal(pricing.GoZeroTime()) {
		return false
	}
	return canonicalUUID(r.CommandID)
}

// EndMeter 描述持久化在 `charge_end_receipt.meter_json` 中的设备结束计量。
type EndMeter struct {
	Segments       []pricing.MeterSegment `json:"segments,omitempty"`
	ChargedWh      uint32                 `json:"charged_wh"`
	ChargedSeconds uint32                 `json:"charged_seconds"`
	EndedAt        time.Time              `json:"ended_at"`
	StopReason     uint8                  `json:"stop_reason"`
	// EnergySuspect 表示同一会话的有效心跳累计量高于结束帧，结束电量尚待核实。
	EnergySuspect bool `json:"energy_suspect,omitempty"`
}

// EndReply 描述设备结束回执请求体及落库结构。
type EndReply struct {
	OrderNo        string   `json:"order_no"`
	ChargeOrderID  uint64   `json:"charge_order_id"`
	StartCommandID string   `json:"start_command_id"`
	StopCommandID  string   `json:"stop_command_id"`
	DeviceID       string   `json:"device_id"`
	PortNo         uint8    `json:"port_no"`
	PortID         uint64   `json:"port_id"`
	Meter          EndMeter `json:"meter"`
}

// LiveFee 描述实时估费的电费、服务费及总费用（分）。
type LiveFee struct {
	ElectricCents int64 `json:"electric_cents"`
	ServiceCents  int64 `json:"service_cents"`
	TotalCents    int64 `json:"total_cents"`
}

// Live 描述进行中充电订单的实时计量与估算费用视图。
type Live struct {
	At             time.Time `json:"at"`
	Stale          bool      `json:"stale"`
	KWh            float64   `json:"kwh"`
	Seconds        uint32    `json:"seconds"`
	Fee            *LiveFee  `json:"fee,omitempty"`
	FeeUnavailable string    `json:"fee_unavailable,omitempty"`
}

// TargetOrder 描述批量拉取实时计量时每笔进行中订单的定位键。
type TargetOrder struct {
	ID        uint64
	DeviceID  string
	PortNo    uint8
	StartedAt time.Time
}

// StopAcceptance 描述 Gateway 受理停机请求返回的持久化命令确认。
type StopAcceptance struct {
	Accepted  bool   `json:"accepted"`
	Stopped   bool   `json:"stopped,omitempty"`
	CommandID string `json:"command_id"`
	Status    string `json:"status"`
}

type lockedOrderEntity struct {
	userID            uint64
	deviceID          string
	portNo            uint8
	paymentOrderID    *uint64
	businessStatus    string
	startedAt         *time.Time
	insuranceFeeCents int64
}

type lockedOrderRowEntity struct {
	UserID            uint64        `db:"user_id"`
	DeviceID          string        `db:"device_id"`
	PortNo            uint8         `db:"port_no"`
	PaymentOrderID    sql.NullInt64 `db:"payment_order_id"`
	BusinessStatus    string        `db:"business_status"`
	StartedAt         sql.NullTime  `db:"started_at"`
	InsuranceFeeCents int64         `db:"insurance_fee_cents"`
}

func toLockedOrder(r lockedOrderRowEntity) *lockedOrderEntity {
	o := &lockedOrderEntity{
		userID:            r.UserID,
		deviceID:          r.DeviceID,
		portNo:            r.PortNo,
		businessStatus:    r.BusinessStatus,
		insuranceFeeCents: r.InsuranceFeeCents,
	}
	if r.PaymentOrderID.Valid && r.PaymentOrderID.Int64 > 0 {
		v := uint64(r.PaymentOrderID.Int64)
		o.paymentOrderID = &v
	}
	if r.StartedAt.Valid {
		t := r.StartedAt.Time.UTC()
		o.startedAt = &t
	}
	return o
}

// lockCardCtx 在 ctx 事务中先锁定关联在线卡会话；普通扫码订单返回 nil error。
func lockCardCtx(ctx context.Context, orderID uint64) error {
	_, err := db.Table("card_charge").
		WhereEq("charge_order_id", orderID).
		LockForUpdate().
		Value[uint64](ctx, "charge_order_id")
	if db.IsNotFound(err) {
		return nil
	}
	return err
}

// lockOrderCtx 在 ctx 事务中锁定未删除充电订单；未找到返回 NotFoundError（匹配 sql.ErrNoRows）。
func lockOrderCtx(ctx context.Context, id uint64, orderNo string) (*lockedOrderEntity, error) {
	row, err := db.Table("charge_order").
		Select("user_id", "device_id", "port_no", "payment_order_id").
		SelectRaw("CAST(business_status AS CHAR) AS business_status").
		Select("started_at", "insurance_fee_cents").
		WhereEq("id", id).
		WhereEq("order_no", orderNo).
		WhereNull("deleted_at").
		LockForUpdate().
		First[lockedOrderRowEntity](ctx)
	if err != nil {
		return nil, err
	}
	return toLockedOrder(row), nil
}

// CalculationNumber 返回订单关联的计费单号：标准 C 订单转换为 B 前缀，历史订单返回 FEE+20 位编号。
func CalculationNumber(orderNo string, id uint64) string {
	if isChargeNumber(orderNo) {
		return "B" + orderNo[1:]
	}
	return formatLegacyCalcNo(id)
}

func formatLegacyCalcNo(id uint64) string {
	const digits = "0123456789"
	var buf [23]byte
	copy(buf[:3], "FEE")
	v := id
	for i := 22; i >= 3; i-- {
		buf[i] = digits[v%10]
		v /= 10
	}
	return string(buf[:])
}

func isChargeNumber(order string) bool {
	if len(order) < 18 || len(order) > 64 || !strings.HasPrefix(order, "C") {
		return false
	}
	stamp := order[1:15]
	for i := 0; i < len(stamp); i++ {
		if stamp[i] < '0' || stamp[i] > '9' {
			return false
		}
	}
	rest := order[15:]
	if len(rest) < 2 {
		return false
	}
	device := rest[:len(rest)-2]
	port := rest[len(rest)-2:]
	if port[0] < '0' || port[0] > '9' || port[1] < '0' || port[1] > '9' || port == "00" {
		return false
	}
	for _, r := range device {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || r == '-' || r >= 0x80) {
			return false
		}
	}
	_, err := time.Parse("20060102150405", stamp)
	return err == nil
}

// EventIDFor 对类型与标识生成稳定的 UUIDv5，对齐 Rust/Go Outbox 幂等事件键。
func EventIDFor(kind, identity string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(kind+":"+identity)).String()
}

func canonicalUUID(val string) bool {
	u, err := uuid.Parse(val)
	if err != nil {
		return false
	}
	return u.String() == val
}

func equalJSONValues(a, b json.RawMessage) bool {
	if !json.Valid(a) || !json.Valid(b) {
		return false
	}
	// 保留原始数值精度，尤其是冻结凭证中的 Snowflake 用户编号。
	decode := func(raw json.RawMessage) any {
		var value any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil {
			return nil
		}
		return normalizeBillingNumbers(value)
	}
	return reflect.DeepEqual(decode(a), decode(b))
}

// normalizeBillingNumbers 精确比较数值，并让旧快照中的 1、1.0、1e0 保持等价。
// 分别保存有效数字和十进制指数，避免按指数大小展开数字。
func normalizeBillingNumbers(v any) any {
	switch n := v.(type) {
	case json.Number:
		token := string(n)
		mantissa, exp, _ := strings.Cut(strings.ToLower(token), "e")
		whole, frac, _ := strings.Cut(mantissa, ".")
		digits := strings.TrimLeft(strings.TrimPrefix(whole, "-")+frac, "0")
		if digits == "" {
			return json.Number("0")
		}
		significant := strings.TrimRight(digits, "0")
		shift := big.NewInt(int64(len(digits) - len(significant) - len(frac)))
		if exp != "" {
			// token 来自 json.Decoder，指数一定是有效的十进制整数。
			exponent, _ := new(big.Int).SetString(exp, 10)
			shift.Add(shift, exponent)
		}
		if strings.HasPrefix(whole, "-") {
			significant = "-" + significant
		}
		return json.Number(significant + "e" + shift.String())
	case []any:
		for i, item := range n {
			n[i] = normalizeBillingNumbers(item)
		}
	case map[string]any:
		for k, item := range n {
			n[k] = normalizeBillingNumbers(item)
		}
	}
	return v
}
