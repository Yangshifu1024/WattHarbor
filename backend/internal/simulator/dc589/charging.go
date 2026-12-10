package dc589

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
	"time"

	"wattharbor/internal/protocol/dc589"
)

const (
	nanosPerSecond = int64(time.Second)
	// maxWireSeconds 为 DC589 协议两字节分钟+一字节秒余数可表达的最大时长。
	maxWireSeconds = uint64(^uint16(0))*60 + 59
)

var (
	bigNanosPerSecond      = big.NewInt(nanosPerSecond)
	bigDeciwattNanosPerMwh = big.NewInt(36 * nanosPerSecond)
)

// Scenario 定义设备运行场景，与旧版模拟器命令行参数完全一致。
type Scenario string

const (
	ScenarioByTime        Scenario = "by-time"
	ScenarioByEnergy      Scenario = "by-energy"
	ScenarioStopOnCommand Scenario = "stop-on-command"
	ScenarioRejectStart   Scenario = "reject-start"
	ScenarioFault         Scenario = "fault"
	ScenarioSilent        Scenario = "silent"
	ScenarioReconnect     Scenario = "reconnect"
)

// ParseScenario 解析并校验命令行场景名称。
func ParseScenario(s string) (Scenario, error) {
	sc := Scenario(s)
	switch sc {
	case ScenarioByTime, ScenarioByEnergy, ScenarioStopOnCommand,
		ScenarioRejectStart, ScenarioFault, ScenarioSilent, ScenarioReconnect:
		return sc, nil
	default:
		return "", fmt.Errorf("未知的模拟场景: %q", s)
	}
}

// PendingReport 保存等待平台确认（BC/B5）的原始帧及本次连接发送时刻。
type PendingReport struct {
	Frame  dc589.Frame
	SentAt *time.Time
}

// LocalStart 描述投币、离线卡或免费按键触发的本地充电请求。
type LocalStart struct {
	Port     uint8
	Consumer uint8
	Card     uint32
	Quantity uint16
}

// Authorization 保存用于匹配重复 B7 授权及构造上报帧的订单核心身份。
type Authorization struct {
	Port     uint8    `json:"port"`
	Number   [8]uint8 `json:"number"`
	Mode     uint8    `json:"mode"`
	Consumer uint8    `json:"consumer"`
	Card     uint32   `json:"card"`
}

func authorizationFromStart(cmd dc589.StartCommand) Authorization {
	return Authorization{
		Port:     cmd.Port,
		Number:   cmd.Order,
		Mode:     cmd.Mode,
		Consumer: cmd.Consumer,
		Card:     cmd.Card,
	}
}

func (a Authorization) equal(other Authorization) bool {
	return a.Port == other.Port &&
		a.Number == other.Number &&
		a.Mode == other.Mode &&
		a.Consumer == other.Consumer &&
		a.Card == other.Card
}

func (a Authorization) isRemote() bool {
	return a.Consumer == 2 || a.Consumer == 3
}

func (a Authorization) byEnergy() bool {
	return a.Mode == 1 || a.Mode == 11
}

func (a Authorization) valid() bool {
	if !dc589.IsBCDOrder(a.Number) {
		return false
	}
	switch a.Mode {
	case 0, 1, 4, 10, 11, 12:
	default:
		return false
	}
	if !a.isRemote() {
		if a.Consumer != 0 && a.Consumer != 1 && a.Consumer != 4 {
			return false
		}
		if a.Mode != 0 && a.Mode != 1 {
			return false
		}
		if a.Number != ([8]uint8{}) {
			return false
		}
	}
	if a.Consumer == 3 && a.Card == 0 {
		return false
	}
	return true
}

// Quota 表示设备按时间或按电量自然结束的授权额度。
type Quota struct {
	IsEnergy  bool
	Duration  time.Duration
	EnergyMwh uint32
}

// ActiveCharge 保存单端口正在进行的充电订单状态、单调锚点及能量累积。
type ActiveCharge struct {
	Authorization   Authorization
	Quota           Quota
	StartedAt       time.Time
	Anchor          time.Time
	ElapsedAtAnchor time.Duration
	MeasuredUntil   time.Duration
	Energy          *big.Int // 单位 0.1 W·ns
	Peak            uint16
	Band            uint8
	Detection       detection
}

func (a *ActiveCharge) elapsed(now time.Time) time.Duration {
	delta := now.Sub(a.Anchor)
	if delta < 0 {
		delta = 0
	}
	return a.ElapsedAtAnchor + delta
}

func (a *ActiveCharge) energyAt(power uint16, elapsed time.Duration) *big.Int {
	total := new(big.Int)
	if a.Energy != nil {
		total.Set(a.Energy)
	}
	if elapsed > a.MeasuredUntil && power > 0 {
		diffNs := big.NewInt(int64(elapsed - a.MeasuredUntil))
		delta := new(big.Int).Mul(diffNs, big.NewInt(int64(power)))
		total.Add(total, delta)
	}
	return total
}

func (a *ActiveCharge) limitElapsed(power uint16) (time.Duration, bool) {
	if !a.Quota.IsEnergy {
		return a.Quota.Duration, true
	}
	target := new(big.Int).Mul(big.NewInt(int64(a.Quota.EnergyMwh)), bigDeciwattNanosPerMwh)
	energy := new(big.Int)
	if a.Energy != nil {
		energy.Set(a.Energy)
	}
	toDeliver := new(big.Int).Sub(target, energy)
	var threshold time.Duration
	if toDeliver.Sign() <= 0 {
		threshold = a.MeasuredUntil
	} else if power == 0 {
		return 0, false
	} else {
		p := big.NewInt(int64(power))
		// div_ceil(toDeliver, power)
		nanos := new(big.Int).Add(toDeliver, new(big.Int).Sub(p, big.NewInt(1)))
		nanos.Quo(nanos, p)
		threshold = a.MeasuredUntil + time.Duration(nanos.Int64())
	}
	secs := int64(threshold / time.Second)
	if threshold%time.Second != 0 {
		secs++
	}
	return time.Duration(secs) * time.Second, true
}

func (a *ActiveCharge) meter(power uint16, elapsed time.Duration) dc589.PortMeter {
	energy := a.energyAt(power, elapsed)
	chargedMwh := new(big.Int).Quo(energy, bigDeciwattNanosPerMwh)
	var remainingSeconds uint64
	var remainingMwh uint64
	if a.Quota.IsEnergy {
		target := uint64(a.Quota.EnergyMwh)
		cm := chargedMwh.Uint64()
		var left uint64
		if target > cm {
			left = target - cm
		}
		remainingMwh = left
		if power > 0 {
			num := new(big.Int).SetUint64(left)
			num.Mul(num, bigDeciwattNanosPerMwh)
			num.Quo(num, bigNanosPerSecond)
			num.Quo(num, big.NewInt(int64(power)))
			remainingSeconds = num.Uint64()
		}
	} else if a.Quota.Duration > elapsed {
		remainingSeconds = uint64((a.Quota.Duration - elapsed) / time.Second)
	}

	chargedSecs := uint64(elapsed / time.Second)
	if remainingSeconds > maxWireSeconds {
		remainingSeconds = maxWireSeconds
	}
	if chargedSecs > maxWireSeconds {
		chargedSecs = maxWireSeconds
	}
	remWh := remainingMwh / 1000
	if remWh > uint64(^uint16(0)) {
		remWh = uint64(^uint16(0))
	}
	chWh := chargedMwh.Uint64() / 1000
	if chWh > uint64(^uint16(0)) {
		chWh = uint64(^uint16(0))
	}
	return dc589.PortMeter{
		Port:             a.Authorization.Port,
		RemainingSeconds: uint32(remainingSeconds),
		ChargedSeconds:   uint32(chargedSecs),
		RemainingWh:      uint16(remWh),
		ChargedWh:        uint16(chWh),
		PowerDeciwatts:   power,
	}
}

func (a *ActiveCharge) portReport(power uint16, now time.Time, debitTenths uint8) dc589.PortChargeReport {
	return dc589.PortChargeReport{
		Meter:       a.meter(power, a.elapsed(now)),
		Order:       a.Authorization.Number,
		StartedAt:   a.StartedAt,
		Mode:        a.Authorization.Mode,
		Consumer:    a.Authorization.Consumer,
		Band:        a.Band,
		DebitTenths: debitTenths,
		Card:        a.Authorization.Card,
	}
}

type completedOrderKey struct {
	Port  uint8
	Order [8]uint8
}

// Charging 维护设备全端口物理状态、活动订单及待确认报文，跨 TCP 重连持久保留。
type Charging struct {
	Ports        []PortReply
	Scenario     Scenario
	Rules        chargingRules
	Active       map[uint8]*ActiveCharge
	Completed    map[completedOrderKey]struct{}
	Pending      map[uint8]*PendingReport
	PendingStart map[uint8]*PendingReport
}

// NewCharging 创建指定端口数、默认输出功率与行为场景的空闲充电状态。
func NewCharging(ports uint8, power uint16, scenario Scenario) *Charging {
	pv := make([]PortReply, ports)
	for i := range pv {
		pv[i] = PortReply{
			Connected:      true,
			PowerDeciwatts: power,
		}
	}
	return &Charging{
		Ports:        pv,
		Scenario:     scenario,
		Rules:        newChargingRules(DefaultSettings()),
		Active:       make(map[uint8]*ActiveCharge),
		Completed:    make(map[completedOrderKey]struct{}),
		Pending:      make(map[uint8]*PendingReport),
		PendingStart: make(map[uint8]*PendingReport),
	}
}

func (c *Charging) portIndex(port uint8) (int, bool) {
	if port == 0 || int(port) > len(c.Ports) {
		return 0, false
	}
	return int(port - 1), true
}

func (c *Charging) effectivePower(port uint8) uint16 {
	return c.Ports[port-1].EffectivePower()
}

func (c *Charging) newCharge(auth Authorization, quota Quota, index int, now, at time.Time) *ActiveCharge {
	phys := c.Ports[index]
	power := phys.EffectivePower()
	var det detection
	det.update(0, power, phys.Connected, c.Rules)
	return &ActiveCharge{
		Authorization: auth,
		Quota:         quota,
		StartedAt:     at,
		Anchor:        now,
		Energy:        big.NewInt(0),
		Peak:          power,
		Band:          1,
		Detection:     det,
	}
}

// Start 处理平台 B7 远程启动命令，返回 B8 响应帧及是否新建了充电订单。
func (c *Charging) Start(frame dc589.Frame, now, at time.Time) (dc589.Frame, bool) {
	cmd, err := dc589.ParseStartCommand(frame)
	if err != nil {
		var p uint8
		if len(frame.Data) > 0 {
			p = frame.Data[0]
		}
		return dc589.StartReply(frame.Session, 2, p), false
	}
	port := cmd.Port
	auth := authorizationFromStart(cmd)
	idx, ok := c.portIndex(port)
	if !ok {
		return dc589.StartReply(frame.Session, 3, port), false
	}
	if c.Ports[idx].Fault != 0 || c.Scenario == ScenarioRejectStart {
		return dc589.StartReply(frame.Session, 1, port), false
	}
	_, hasPending := c.Pending[port]
	_, wasCompleted := c.Completed[completedOrderKey{Port: port, Order: cmd.Order}]
	if !auth.valid() || !auth.isRemote() || cmd.Quantity == 0 || hasPending || wasCompleted {
		return dc589.StartReply(frame.Session, 2, port), false
	}
	if existing, busy := c.Active[port]; busy {
		if existing.Authorization.equal(auth) {
			return dc589.StartReply(frame.Session, 0, port), false
		}
		return dc589.StartReply(frame.Session, 2, port), false
	}
	var quota Quota
	if auth.byEnergy() {
		quota = Quota{IsEnergy: true, EnergyMwh: uint32(cmd.Quantity) * 1000}
	} else {
		quota = Quota{Duration: time.Duration(cmd.Quantity) * time.Minute}
	}
	c.Active[port] = c.newCharge(auth, quota, idx, now, at)
	return dc589.StartReply(frame.Session, 0, port), true
}

// StartLocal 触发本地投币/离线卡/免费按键启动并生成待确认 B4 报告。
func (c *Charging) StartLocal(input LocalStart, now, at time.Time, settings Settings) error {
	idx, ok := c.portIndex(input.Port)
	if !ok {
		return errors.New("端口号越界")
	}
	if input.Consumer != 0 && input.Consumer != 1 && input.Consumer != 4 {
		return errors.New("本地启动的消费类型必须为 0、1 或 4")
	}
	if c.Ports[idx].Fault != 0 ||
		c.Active[input.Port] != nil ||
		c.Pending[input.Port] != nil ||
		c.PendingStart[input.Port] != nil {
		return errors.New("端口忙碌、故障或仍有未确认报告")
	}
	cfg := settings.Parameters.Table()
	qty := input.Quantity
	if qty == 0 {
		if input.Consumer == 1 {
			qty = cfg.LocalCardTime
		} else {
			qty = cfg.LocalCoinTime
		}
	}
	if qty == 0 {
		return errors.New("本地启动额度必须大于零")
	}
	var mode uint8
	var quota Quota
	if cfg.RunMode == 3 || cfg.RunMode == 4 {
		mode = 1
		quota = Quota{IsEnergy: true, EnergyMwh: uint32(qty) * 10000}
	} else {
		quota = Quota{Duration: time.Duration(qty) * time.Minute}
	}
	active := c.newCharge(Authorization{
		Port:     input.Port,
		Mode:     mode,
		Consumer: input.Consumer,
		Card:     input.Card,
	}, quota, idx, now, at)
	report := active.portReport(c.effectivePower(input.Port), now, uint8(cfg.CardAmountCents/10))
	frame, err := dc589.LocalStartReport(report)
	if err != nil {
		return err
	}
	c.Active[input.Port] = active
	c.PendingStart[input.Port] = &PendingReport{Frame: frame}
	return nil
}

// Stop 处理平台 B9 远程停机指令，活动订单先冻结 BB 并返回 BA。
func (c *Charging) Stop(frame dc589.Frame, now time.Time) (dc589.Frame, bool, error) {
	port, err := dc589.ParseStopCommand(frame)
	if err != nil {
		return dc589.Frame{}, false, err
	}
	idx, ok := c.portIndex(port)
	if !ok {
		return dc589.StopReply(frame.Session, 0, port), false, nil
	}
	faulty := c.Ports[idx].Fault != 0
	active, exists := c.Active[port]
	if !exists {
		code := uint8(1)
		if faulty {
			code = 4
		}
		return dc589.StopReply(frame.Session, code, port), false, nil
	}
	if err := c.finish(port, active.elapsed(now), 7); err != nil {
		return dc589.Frame{}, false, err
	}
	code := uint8(0x10)
	if faulty {
		code = 4
	}
	return dc589.StopReply(frame.Session, code, port), true, nil
}

// CompleteDue 结算并结束最早到期的设备停机或自然结束订单。
func (c *Charging) CompleteDue(now time.Time) (bool, error) {
	type dueEntry struct {
		port   uint8
		limit  time.Duration
		reason uint8
	}
	var due []dueEntry
	for _, port := range c.sortedActivePorts() {
		active := c.Active[port]
		var hasBest bool
		var bestLimit time.Duration
		var bestReason uint8
		if active.Authorization.Mode < 10 {
			if l, r, ok := active.Detection.deadline(c.Rules); ok {
				hasBest = true
				bestLimit = l
				bestReason = r
			}
		}
		if c.Scenario != ScenarioStopOnCommand {
			if qLimit, ok := active.limitElapsed(c.effectivePower(port)); ok {
				qReason := uint8(0)
				if active.Authorization.byEnergy() {
					qReason = 10
				}
				if !hasBest || qLimit < bestLimit {
					hasBest = true
					bestLimit = qLimit
					bestReason = qReason
				}
			}
		}
		if hasBest && active.elapsed(now) >= bestLimit {
			due = append(due, dueEntry{port: port, limit: bestLimit, reason: bestReason})
		}
	}
	for _, item := range due {
		if err := c.finish(item.port, item.limit, item.reason); err != nil {
			return false, err
		}
	}
	return len(due) > 0, nil
}

// Configure 先按旧规则结清到期订单，再应用新主板参数。
func (c *Charging) Configure(settings Settings, now time.Time) (bool, error) {
	finished, err := c.CompleteDue(now)
	if err != nil {
		return false, err
	}
	rules := newChargingRules(settings)
	for _, port := range c.sortedActivePorts() {
		active := c.Active[port]
		if c.Rules.removal != rules.removal {
			active.Detection.removedSince = nil
		}
		if c.Rules.hasFull != rules.hasFull || c.Rules.full != rules.full {
			active.Detection.floatingSince = nil
		}
		phys := c.Ports[port-1]
		active.Detection.update(active.elapsed(now), phys.EffectivePower(), phys.Connected, rules)
	}
	c.Rules = rules
	return finished, nil
}

// UpdateBands 推进活动订单升档并生成待上报的 C2 报文。
func (c *Charging) UpdateBands(now time.Time) ([]dc589.Frame, error) {
	var reports []dc589.Frame
	for _, port := range c.sortedActivePorts() {
		active := c.Active[port]
		frame, err := active.updateBand(c.effectivePower(port), active.elapsed(now), c.Rules)
		if err != nil {
			return nil, err
		}
		if frame != nil {
			reports = append(reports, *frame)
		}
	}
	return reports, nil
}

// InjectFaults 结束达到故障场景延迟的活动订单，返回触发了 C0 的端口号列表。
func (c *Charging) InjectFaults(now time.Time, after time.Duration) ([]uint8, error) {
	var ports []uint8
	for _, port := range c.sortedActivePorts() {
		if c.Active[port].elapsed(now) >= after {
			ports = append(ports, port)
		}
	}
	for _, port := range ports {
		if err := c.finish(port, after, 3); err != nil {
			return nil, err
		}
	}
	return ports, nil
}

// Restart 在设备复位前按故障原因（3）结束所有活动订单。
func (c *Charging) Restart(now time.Time) error {
	for _, port := range c.sortedActivePorts() {
		elapsed := c.Active[port].elapsed(now)
		if err := c.finish(port, elapsed, 3); err != nil {
			return err
		}
	}
	return nil
}

func (c *Charging) finish(port uint8, elapsed time.Duration, reason uint8) error {
	active := c.Active[port]
	meter := active.meter(c.effectivePower(port), elapsed)
	baseRatio, bandRatio := c.Rules.ratioForBand(1), c.Rules.ratioForBand(active.Band)
	if active.Band > 1 && bandRatio < baseRatio {
		// BB 上报基准档的剩余时长，实时遥测与实际结束条件仍按折扣后的余额。
		meter.RemainingSeconds = uint32(min(uint64(meter.RemainingSeconds)*baseRatio/bandRatio, maxWireSeconds))
	}
	auth := active.Authorization
	var amountCents uint16
	if auth.Consumer == 0 || auth.Consumer == 1 {
		amountCents = c.Rules.amountCents
	}
	frame, err := dc589.ChargeEnd(dc589.ChargeEndReport{
		Order:       auth.Number,
		StartedAt:   active.StartedAt,
		EndedAt:     active.StartedAt.Add(time.Duration(meter.ChargedSeconds) * time.Second),
		Meter:       meter,
		Mode:        auth.Mode,
		Consumer:    auth.Consumer,
		Card:        auth.Card,
		Reason:      reason,
		AmountCents: amountCents,
		Band:        active.Band,
	})
	if err != nil {
		return err
	}
	if auth.isRemote() {
		c.Completed[completedOrderKey{Port: port, Order: auth.Number}] = struct{}{}
	}
	delete(c.Active, port)
	c.Pending[port] = &PendingReport{Frame: frame}
	return nil
}

// AcknowledgeLocal 确认本次连接已发送 B4 的 B5 响应。
func (c *Charging) AcknowledgeLocal(frame dc589.Frame) bool {
	port, ok := dc589.ParseLocalStartAck(frame)
	if !ok {
		return false
	}
	report, exists := c.PendingStart[port]
	if !exists || report.SentAt == nil {
		return false
	}
	delete(c.PendingStart, port)
	return true
}

// Acknowledge 仅在本次连接已发送 BB 时确认对应端口的成功 BC 应答。
func (c *Charging) Acknowledge(frame dc589.Frame) bool {
	port, ok := dc589.ParseChargeEndAck(frame)
	if !ok {
		return false
	}
	report, exists := c.Pending[port]
	if !exists || report.SentAt == nil {
		return false
	}
	delete(c.Pending, port)
	return true
}

// Telemetry 返回全端口当前状态数组与活动端口计量切片（故障码优先于充电态）。
func (c *Charging) Telemetry(now time.Time) ([]uint8, []dc589.PortMeter) {
	states := make([]uint8, len(c.Ports))
	for i, p := range c.Ports {
		states[i] = p.Fault
	}
	activePorts := c.sortedActivePorts()
	meters := make([]dc589.PortMeter, 0, len(activePorts))
	for _, port := range activePorts {
		if states[port-1] == 0 {
			states[port-1] = 1
		}
		active := c.Active[port]
		meters = append(meters, active.meter(c.effectivePower(port), active.elapsed(now)))
	}
	return states, meters
}

// PortReport 生成回应 B2 单端口查询的 B3 帧。
func (c *Charging) PortReport(session [6]byte, port uint8, now time.Time, debitTenths uint8) (dc589.Frame, error) {
	idx, ok := c.portIndex(port)
	if !ok {
		return dc589.SinglePortReply(session, port, 0xff, nil)
	}
	active := c.Active[port]
	status := c.Ports[idx].Fault
	if status == 0 && active != nil {
		status = 1
	}
	var report *dc589.PortChargeReport
	if active != nil {
		r := active.portReport(c.effectivePower(port), now, debitTenths)
		report = &r
	}
	return dc589.SinglePortReply(session, port, status, report)
}

// IsCharging 返回是否仍有活动充电订单。
func (c *Charging) IsCharging() bool {
	return len(c.Active) > 0
}

// UpdatePort 先按当前配置结算到期订单、冻结旧功率区间，再更新端口物理属性。
func (c *Charging) UpdatePort(port uint8, now time.Time, update func(*PortReply)) (bool, error) {
	idx, ok := c.portIndex(port)
	if !ok {
		return false, errors.New("端口号越界")
	}
	finished, err := c.CompleteDue(now)
	if err != nil {
		return false, err
	}
	prev := c.effectivePower(port)
	update(&c.Ports[idx])
	curr := c.effectivePower(port)
	if active, exists := c.Active[port]; exists {
		elapsed := active.elapsed(now)
		if prev != curr {
			active.Energy = active.energyAt(prev, elapsed)
			active.MeasuredUntil = elapsed
			if curr > active.Peak {
				active.Peak = curr
			}
		}
		active.Detection.update(elapsed, curr, c.Ports[idx].Connected, c.Rules)
	}
	return finished, nil
}

// PresentCardRef 返回指定端口的贴卡槽指针。
func (c *Charging) PresentCardRef(port uint8) (*uint32, error) {
	idx, ok := c.portIndex(port)
	if !ok {
		return nil, errors.New("端口号越界")
	}
	return &c.Ports[idx].PresentCard, nil
}

// Snapshot 生成控制端使用的模拟板实时状态快照。
func (c *Charging) Snapshot(online bool, period time.Duration, now time.Time, sensors Sensors, cards *Cards, settings Settings) Snapshot {
	ports := make(map[uint8]PortReply, len(c.Ports))
	for idx, p := range c.Ports {
		ports[uint8(idx+1)] = p
	}
	activePorts := c.sortedActivePorts()
	chargingViews := make([]ChargeReply, 0, len(activePorts))
	for _, port := range activePorts {
		active := c.Active[port]
		effPower := c.effectivePower(port)
		elapsed := active.elapsed(now)
		energyNs := active.energyAt(effPower, elapsed)
		energyDs := new(big.Int).Quo(energyNs, bigNanosPerSecond)
		var energyVal uint64
		if energyDs.IsUint64() {
			energyVal = energyDs.Uint64()
		} else {
			energyVal = ^uint64(0)
		}
		meter := active.meter(effPower, elapsed)
		chargingViews = append(chargingViews, ChargeReply{
			Port:             port,
			Order:            active.Authorization.Number,
			OrderNo:          formatBCDOrder(active.Authorization.Number),
			Mode:             active.Authorization.Mode,
			Consumer:         active.Authorization.Consumer,
			Card:             active.Authorization.Card,
			Band:             active.Band,
			Energy:           energyVal,
			ChargedSeconds:   meter.ChargedSeconds,
			RemainingSeconds: meter.RemainingSeconds,
			ChargedWh:        meter.ChargedWh,
			RemainingWh:      meter.RemainingWh,
			PowerDeciwatts:   meter.PowerDeciwatts,
		})
	}
	cardCopy := make(map[uint32]CardStatus, len(cards.Statuses))
	for k, v := range cards.Statuses {
		cardCopy[k] = v
	}
	return Snapshot{
		Online:               online,
		Scenario:             string(c.Scenario),
		VoltageV:             sensors.VoltageV,
		TemperatureC:         sensors.TemperatureC,
		Smoke:                sensors.Smoke,
		TemperatureGuard:     sensors.TemperatureGuard,
		Cards:                cardCopy,
		Config:               settings.Parameters.Table(),
		RemovePowerDeciwatts: settings.RemovePowerDeciwatts,
		Ports:                ports,
		Charging:             chargingViews,
		HeartbeatSeconds:     uint16(period / time.Second),
		PendingStarts:        len(c.PendingStart),
		PendingEnds:          len(c.Pending),
	}
}

func formatBCDOrder(order [8]uint8) string {
	var buf [16]byte
	const hexDigits = "0123456789ABCDEF"
	for i, b := range order {
		buf[i*2] = hexDigits[b>>4]
		buf[i*2+1] = hexDigits[b&0x0f]
	}
	return string(buf[:])
}

func (c *Charging) sortedActivePorts() []uint8 {
	ports := make([]uint8, 0, len(c.Active))
	for p := range c.Active {
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	return ports
}

func (c *Charging) sortedPendingPorts() []uint8 {
	ports := make([]uint8, 0, len(c.Pending))
	for p := range c.Pending {
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	return ports
}

func (c *Charging) sortedPendingStartPorts() []uint8 {
	ports := make([]uint8, 0, len(c.PendingStart))
	for p := range c.PendingStart {
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	return ports
}
