package manager

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"wattharbor/internal/simulator/dc589"
)

const (
	maxBatchCount = 100
	devBoardID1   = "5348240514082652"
	devBoardID2   = "5348240514082653"
)

var (
	// ErrNotFound 表示请求的模拟器 ID 不存在。
	ErrNotFound = errors.New("模拟器不存在")
	// ErrInvalidConfig 表示模拟器配置或参数不合法。
	ErrInvalidConfig = errors.New("模拟器配置无效")
)

type managedSimulator struct {
	id        string
	createdAt time.Time
	cfg       SimulatorConfig
	inst      *dc589.Instance
}

// Manager 负责管理多台模拟器的创建、启停、热更新、导入导出和变更订阅广播。
type Manager struct {
	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu      sync.RWMutex
	seq     uint64
	order   []string
	items   map[string]*managedSimulator
	subMu   sync.Mutex
	subs    map[uint64]chan struct{}
	subSeq  uint64
	closing bool
}

// New 创建一个初始列表为空的多实例模拟器管理器。
func New() *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		baseCtx:    ctx,
		baseCancel: cancel,
		items:      make(map[string]*managedSimulator),
		subs:       make(map[uint64]chan struct{}),
	}
}

// Close 停止全部运行中的模拟器并关闭管理器后台上下文。
func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	insts := make([]*dc589.Instance, 0, len(m.order))
	for _, id := range m.order {
		if ms, ok := m.items[id]; ok {
			insts = append(insts, ms.inst)
		}
	}
	m.mu.Unlock()

	m.baseCancel()
	for _, inst := range insts {
		inst.Stop()
	}
}

// Subscribe 注册一个状态变更订阅通道，当任意实例或列表变化时收到非阻塞通知。
func (m *Manager) Subscribe(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	m.subMu.Lock()
	m.subSeq++
	id := m.subSeq
	m.subs[id] = ch
	m.subMu.Unlock()

	go func() {
		<-ctx.Done()
		m.subMu.Lock()
		delete(m.subs, id)
		m.subMu.Unlock()
	}()
	return ch
}

func (m *Manager) notify() {
	m.subMu.Lock()
	for _, ch := range m.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	m.subMu.Unlock()
}

// List 返回所有模拟器的当前运行摘要与聚合统计。
func (m *Manager) List() SimulatorListReply {
	m.mu.RLock()
	entries := make([]*managedSimulator, 0, len(m.order))
	for _, id := range m.order {
		if ms, ok := m.items[id]; ok {
			entries = append(entries, ms)
		}
	}
	m.mu.RUnlock()

	items := make([]SimulatorSummaryReply, 0, len(entries))
	var stats FleetStatsReply
	stats.Total = len(entries)
	for _, ms := range entries {
		sum := summarize(ms)
		if sum.Running {
			stats.Running++
		}
		if sum.Online {
			stats.Online++
		}
		stats.ChargingPorts += sum.ActiveChargingCount
		items = append(items, sum)
	}
	return SimulatorListReply{Items: items, Stats: stats}
}

// Get 返回指定模拟器的完整配置、实时快照及日志详情。
func (m *Manager) Get(id string, includeFrames bool) (SimulatorDetailReply, bool) {
	m.mu.RLock()
	ms, ok := m.items[id]
	if !ok {
		m.mu.RUnlock()
		return SimulatorDetailReply{}, false
	}
	cfg := ms.cfg
	inst := ms.inst
	createdAt := ms.createdAt
	m.mu.RUnlock()

	return buildDetail(id, createdAt, cfg, inst, includeFrames), true
}

// Create 创建单台模拟器，并按 AutoStart 决定是否立即启动。
func (m *Manager) Create(req CreateSimulatorRequest) (SimulatorDetailReply, error) {
	cfg, err := normalizeCreateConfig(req)
	if err != nil {
		return SimulatorDetailReply{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	inst, err := dc589.NewInstance(cfg.ToDC589Options(), m.notify)
	if err != nil {
		return SimulatorDetailReply{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return SimulatorDetailReply{}, errors.New("管理器正在关闭")
	}
	m.seq++
	id := fmt.Sprintf("sim-%d", m.seq)
	if cfg.Name == "" {
		cfg.Name = fmt.Sprintf("模拟器 #%d", m.seq)
	}
	ms := &managedSimulator{
		id:        id,
		createdAt: time.Now().UTC(),
		cfg:       cfg,
		inst:      inst,
	}
	m.items[id] = ms
	m.order = append(m.order, id)
	m.mu.Unlock()

	if req.AutoStart {
		if err := inst.Start(m.baseCtx); err != nil {
			return SimulatorDetailReply{}, err
		}
	}
	m.notify()
	return buildDetail(id, ms.createdAt, cfg, inst, true), nil
}

// BatchCreate 批量创建 N 台板号顺序递增的模拟器。
func (m *Manager) BatchCreate(req BatchCreateRequest) (ActionReply, error) {
	if req.Count < 1 || req.Count > maxBatchCount {
		return ActionReply{}, fmt.Errorf("%w: 批量数量必须在 1 至 %d 之间", ErrInvalidConfig, maxBatchCount)
	}
	startID := strings.TrimSpace(req.StartBoardID)
	if startID == "" {
		startID = m.nextBoardIDLocked()
	}
	baseNum, ok := parseBoardNumber(startID)
	if !ok {
		return ActionReply{}, fmt.Errorf("%w: 起始板号必须为 16 位十进制数字", ErrInvalidConfig)
	}
	prefix := strings.TrimSpace(req.NamePrefix)
	if prefix == "" {
		prefix = "模拟器"
	}

	type pendingSim struct {
		cfg  SimulatorConfig
		inst *dc589.Instance
	}
	built := make([]pendingSim, 0, req.Count)
	for i := 0; i < req.Count; i++ {
		num := new(big.Int).Add(baseNum, big.NewInt(int64(i)))
		numStr := num.String()
		if len(numStr) > 16 {
			return ActionReply{}, fmt.Errorf("%w: 递增后的板号超出 16 位限制", ErrInvalidConfig)
		}
		boardID := strings.Repeat("0", 16-len(numStr)) + numStr
		cfg, err := normalizeCreateConfig(CreateSimulatorRequest{
			Name:                  fmt.Sprintf("%s #%d", prefix, i+1),
			Protocol:              req.Protocol,
			Gateway:               req.Gateway,
			BoardID:               boardID,
			HardwareVersion:       req.HardwareVersion,
			SoftwareID:            req.SoftwareID,
			SoftwareVersion:       req.SoftwareVersion,
			ModuleID:              req.ModuleID,
			SIM:                   req.SIM,
			Signal:                req.Signal,
			Ports:                 req.Ports,
			HeartbeatSeconds:      req.HeartbeatSeconds,
			Scenario:              req.Scenario,
			ReconnectAfterSeconds: req.ReconnectAfterSeconds,
			FaultAfterSeconds:     req.FaultAfterSeconds,
			PowerDeciwatts:        req.PowerDeciwatts,
		})
		if err != nil {
			return ActionReply{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
		inst, err := dc589.NewInstance(cfg.ToDC589Options(), m.notify)
		if err != nil {
			return ActionReply{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
		built = append(built, pendingSim{cfg: cfg, inst: inst})
	}

	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return ActionReply{}, errors.New("管理器正在关闭")
	}
	created := make([]*managedSimulator, 0, len(built))
	for _, b := range built {
		m.seq++
		id := fmt.Sprintf("sim-%d", m.seq)
		ms := &managedSimulator{
			id:        id,
			createdAt: time.Now().UTC(),
			cfg:       b.cfg,
			inst:      b.inst,
		}
		m.items[id] = ms
		m.order = append(m.order, id)
		created = append(created, ms)
	}
	m.mu.Unlock()

	if req.AutoStart {
		for _, ms := range created {
			_ = ms.inst.Start(m.baseCtx)
		}
	}
	m.notify()

	summaries := make([]SimulatorSummaryReply, 0, len(created))
	for _, ms := range created {
		summaries = append(summaries, summarize(ms))
	}
	return ActionReply{
		Message: fmt.Sprintf("已批量创建 %d 台模拟器", len(created)),
		Created: len(created),
		Items:   summaries,
	}, nil
}

// CreateDevPreset 一键导入与 central dev-prepare 配套的两台本地联调设备（已存在同板号时跳过）。
func (m *Manager) CreateDevPreset(req DevPresetRequest) (ActionReply, error) {
	gw := strings.TrimSpace(req.Gateway)
	if gw == "" {
		gw = dc589.DefaultOptions().Gateway
	}
	presets := []struct {
		name    string
		boardID string
		sim     string
	}{
		{name: "联调桩 #1", boardID: devBoardID1, sim: "89860000000000000001"},
		{name: "联调桩 #2", boardID: devBoardID2, sim: "89860000000000000002"},
	}

	m.mu.RLock()
	existingBoards := make(map[string]struct{}, len(m.items))
	for _, ms := range m.items {
		existingBoards[ms.cfg.BoardID] = struct{}{}
	}
	m.mu.RUnlock()

	var createdItems []SimulatorSummaryReply
	skipped := 0
	for _, p := range presets {
		if _, dup := existingBoards[p.boardID]; dup {
			skipped++
			continue
		}
		detail, err := m.Create(CreateSimulatorRequest{
			Name:      p.name,
			Protocol:  ProtocolDC589,
			Gateway:   gw,
			BoardID:   p.boardID,
			SIM:       p.sim,
			Ports:     2,
			Scenario:  string(dc589.ScenarioByEnergy),
			AutoStart: req.AutoStart,
		})
		if err != nil {
			return ActionReply{}, err
		}
		createdItems = append(createdItems, summarizeFromDetail(detail))
	}
	return ActionReply{
		Message: fmt.Sprintf("预设导入完成：新增 %d 台，跳过 %d 台", len(createdItems), skipped),
		Created: len(createdItems),
		Skipped: skipped,
		Items:   createdItems,
	}, nil
}

// Update 更新指定模拟器配置：运行期参数在线热更新，连接/身份/端口数变更在运行中自动重建并重连。
func (m *Manager) Update(ctx context.Context, id string, req UpdateSimulatorRequest) (SimulatorDetailReply, bool, error) {
	m.mu.RLock()
	ms, ok := m.items[id]
	if !ok {
		m.mu.RUnlock()
		return SimulatorDetailReply{}, false, ErrNotFound
	}
	oldCfg := ms.cfg
	oldInst := ms.inst
	createdAt := ms.createdAt
	m.mu.RUnlock()

	nextCfg, err := normalizeUpdateConfig(req, oldCfg)
	if err != nil {
		return SimulatorDetailReply{}, false, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}

	needRebuild := oldCfg.Protocol != nextCfg.Protocol ||
		oldCfg.Gateway != nextCfg.Gateway ||
		oldCfg.BoardID != nextCfg.BoardID ||
		oldCfg.Ports != nextCfg.Ports ||
		oldCfg.HardwareVersion != nextCfg.HardwareVersion ||
		oldCfg.SoftwareID != nextCfg.SoftwareID ||
		oldCfg.SoftwareVersion != nextCfg.SoftwareVersion ||
		oldCfg.ModuleID != nextCfg.ModuleID ||
		oldCfg.SIM != nextCfg.SIM ||
		oldCfg.Signal != nextCfg.Signal

	if !needRebuild {
		if err := oldInst.ApplyRuntimeUpdate(ctx, nextCfg.ToDC589Options(), req.ApplyPowerToPorts); err != nil {
			return SimulatorDetailReply{}, false, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
		m.mu.Lock()
		if cur, exists := m.items[id]; exists && cur.inst == oldInst {
			cur.cfg = nextCfg
		}
		m.mu.Unlock()
		m.notify()
		return buildDetail(id, createdAt, nextCfg, oldInst, true), false, nil
	}

	newInst, err := dc589.NewInstance(nextCfg.ToDC589Options(), m.notify)
	if err != nil {
		return SimulatorDetailReply{}, false, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	wasRunning := oldInst.Running()
	if wasRunning {
		oldInst.Stop()
	}

	m.mu.Lock()
	cur, exists := m.items[id]
	if !exists {
		m.mu.Unlock()
		return SimulatorDetailReply{}, false, ErrNotFound
	}
	cur.cfg = nextCfg
	cur.inst = newInst
	m.mu.Unlock()

	if wasRunning {
		if err := newInst.Start(m.baseCtx); err != nil {
			return SimulatorDetailReply{}, true, err
		}
	}
	m.notify()
	return buildDetail(id, createdAt, nextCfg, newInst, true), wasRunning, nil
}

// Start 启动指定模拟器实例。
func (m *Manager) Start(id string) (SimulatorDetailReply, error) {
	m.mu.RLock()
	ms, ok := m.items[id]
	if !ok {
		m.mu.RUnlock()
		return SimulatorDetailReply{}, ErrNotFound
	}
	inst := ms.inst
	cfg := ms.cfg
	createdAt := ms.createdAt
	m.mu.RUnlock()

	if err := inst.Start(m.baseCtx); err != nil {
		return SimulatorDetailReply{}, err
	}
	m.notify()
	return buildDetail(id, createdAt, cfg, inst, true), nil
}

// Stop 停止指定模拟器实例。
func (m *Manager) Stop(id string) (SimulatorDetailReply, error) {
	m.mu.RLock()
	ms, ok := m.items[id]
	if !ok {
		m.mu.RUnlock()
		return SimulatorDetailReply{}, ErrNotFound
	}
	inst := ms.inst
	cfg := ms.cfg
	createdAt := ms.createdAt
	m.mu.RUnlock()

	inst.Stop()
	m.notify()
	return buildDetail(id, createdAt, cfg, inst, true), nil
}

// Restart 重启指定模拟器实例（停止后重新建立连接）。
func (m *Manager) Restart(id string) (SimulatorDetailReply, error) {
	m.mu.RLock()
	ms, ok := m.items[id]
	if !ok {
		m.mu.RUnlock()
		return SimulatorDetailReply{}, ErrNotFound
	}
	inst := ms.inst
	cfg := ms.cfg
	createdAt := ms.createdAt
	m.mu.RUnlock()

	inst.Stop()
	if err := inst.Start(m.baseCtx); err != nil {
		return SimulatorDetailReply{}, err
	}
	m.notify()
	return buildDetail(id, createdAt, cfg, inst, true), nil
}

// Clone 复制现有模拟器配置并自动生成下一个未占用的 16 位板号（默认停止态）。
func (m *Manager) Clone(id string) (SimulatorDetailReply, error) {
	m.mu.RLock()
	ms, ok := m.items[id]
	if !ok {
		m.mu.RUnlock()
		return SimulatorDetailReply{}, ErrNotFound
	}
	cfg := ms.cfg
	m.mu.RUnlock()

	nextBoard := m.nextBoardAfter(cfg.BoardID)
	return m.Create(CreateSimulatorRequest{
		Name:                  cfg.Name + " (副本)",
		Protocol:              cfg.Protocol,
		Gateway:               cfg.Gateway,
		BoardID:               nextBoard,
		HardwareVersion:       cfg.HardwareVersion,
		SoftwareID:            cfg.SoftwareID,
		SoftwareVersion:       cfg.SoftwareVersion,
		ModuleID:              cfg.ModuleID,
		SIM:                   cfg.SIM,
		Signal:                cfg.Signal,
		Ports:                 cfg.Ports,
		HeartbeatSeconds:      cfg.HeartbeatSeconds,
		Scenario:              cfg.Scenario,
		ReconnectAfterSeconds: cfg.ReconnectAfterSeconds,
		FaultAfterSeconds:     cfg.FaultAfterSeconds,
		PowerDeciwatts:        cfg.PowerDeciwatts,
		AutoStart:             false,
	})
}

// Delete 停止并移除指定模拟器。
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	ms, ok := m.items[id]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	delete(m.items, id)
	nextOrder := make([]string, 0, len(m.order)-1)
	for _, itemID := range m.order {
		if itemID != id {
			nextOrder = append(nextOrder, itemID)
		}
	}
	m.order = nextOrder
	m.mu.Unlock()

	ms.inst.Stop()
	m.notify()
	return nil
}

// StartAll 启动全部未在运行中的模拟器。
func (m *Manager) StartAll() ActionReply {
	m.mu.RLock()
	insts := make([]*dc589.Instance, 0, len(m.order))
	for _, id := range m.order {
		if ms, ok := m.items[id]; ok {
			insts = append(insts, ms.inst)
		}
	}
	m.mu.RUnlock()

	affected := 0
	for _, inst := range insts {
		if !inst.Running() {
			if err := inst.Start(m.baseCtx); err == nil {
				affected++
			}
		}
	}
	m.notify()
	return ActionReply{
		Message:  fmt.Sprintf("已启动 %d 台模拟器", affected),
		Affected: affected,
	}
}

// StopAll 停止全部运行中的模拟器。
func (m *Manager) StopAll() ActionReply {
	m.mu.RLock()
	insts := make([]*dc589.Instance, 0, len(m.order))
	for _, id := range m.order {
		if ms, ok := m.items[id]; ok {
			insts = append(insts, ms.inst)
		}
	}
	m.mu.RUnlock()

	affected := 0
	for _, inst := range insts {
		if inst.Running() {
			inst.Stop()
			affected++
		}
	}
	m.notify()
	return ActionReply{
		Message:  fmt.Sprintf("已停止 %d 台模拟器", affected),
		Affected: affected,
	}
}

// DispatchEvent 向指定模拟器投递单设备控制事件并返回最新快照。
func (m *Manager) DispatchEvent(ctx context.Context, id string, ev dc589.ControlEvent) (*dc589.Snapshot, error) {
	m.mu.RLock()
	ms, ok := m.items[id]
	if !ok {
		m.mu.RUnlock()
		return nil, ErrNotFound
	}
	inst := ms.inst
	m.mu.RUnlock()

	snap, errMsg, ok := inst.Control(ctx, ev)
	if !ok {
		return nil, errors.New("设备控制超时或正在停止")
	}
	if errMsg != "" {
		return nil, fmt.Errorf("%w: %s", ErrInvalidConfig, errMsg)
	}
	if ev.Type == "runtime-tuning" {
		m.mu.Lock()
		if cur, exists := m.items[id]; exists && cur.inst == inst {
			opts := inst.Options()
			cur.cfg.Scenario = opts.Scenario
			cur.cfg.HeartbeatSeconds = opts.HeartbeatSeconds
			cur.cfg.ReconnectAfterSeconds = opts.ReconnectAfterSeconds
			cur.cfg.FaultAfterSeconds = opts.FaultAfterSeconds
			cur.cfg.PowerDeciwatts = opts.PowerDeciwatts
		}
		m.mu.Unlock()
	}
	return snap, nil
}

// ClearLogs 清空指定模拟器的日志缓冲。
func (m *Manager) ClearLogs(id string) error {
	m.mu.RLock()
	ms, ok := m.items[id]
	if !ok {
		m.mu.RUnlock()
		return ErrNotFound
	}
	inst := ms.inst
	m.mu.RUnlock()

	inst.ClearLogs()
	return nil
}

// ExportConfigs 导出当前全部模拟器配置 JSON 结构。
func (m *Manager) ExportConfigs() ExportConfigReply {
	m.mu.RLock()
	out := make([]CreateSimulatorRequest, 0, len(m.order))
	for _, id := range m.order {
		ms, ok := m.items[id]
		if !ok {
			continue
		}
		c := ms.cfg
		out = append(out, CreateSimulatorRequest{
			Name:                  c.Name,
			Protocol:              c.Protocol,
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
			AutoStart:             ms.inst.Running(),
		})
	}
	m.mu.RUnlock()

	return ExportConfigReply{
		Version:    1,
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
		Simulators: out,
	}
}

// ImportConfigs 按追加或替换模式批量导入配置，先校验全部配置再执行变更。
func (m *Manager) ImportConfigs(req ImportConfigRequest) (ActionReply, error) {
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "append"
	}
	if mode != "append" && mode != "replace" {
		return ActionReply{}, fmt.Errorf("%w: 导入模式必须为 append 或 replace", ErrInvalidConfig)
	}
	if len(req.Simulators) == 0 {
		return ActionReply{}, fmt.Errorf("%w: 导入列表不能为空", ErrInvalidConfig)
	}
	if len(req.Simulators) > maxBatchCount {
		return ActionReply{}, fmt.Errorf("%w: 单次最多导入 %d 台模拟器", ErrInvalidConfig, maxBatchCount)
	}

	type prepared struct {
		cfg       SimulatorConfig
		inst      *dc589.Instance
		autoStart bool
	}
	items := make([]prepared, 0, len(req.Simulators))
	for _, item := range req.Simulators {
		cfg, err := normalizeCreateConfig(item)
		if err != nil {
			return ActionReply{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
		inst, err := dc589.NewInstance(cfg.ToDC589Options(), m.notify)
		if err != nil {
			return ActionReply{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
		items = append(items, prepared{
			cfg:       cfg,
			inst:      inst,
			autoStart: item.AutoStart,
		})
	}

	var oldInsts []*dc589.Instance
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return ActionReply{}, errors.New("管理器正在关闭")
	}
	if mode == "replace" {
		for _, id := range m.order {
			if ms, ok := m.items[id]; ok {
				oldInsts = append(oldInsts, ms.inst)
			}
		}
		m.items = make(map[string]*managedSimulator, len(items))
		m.order = nil
	}
	created := make([]*managedSimulator, 0, len(items))
	for _, item := range items {
		m.seq++
		id := fmt.Sprintf("sim-%d", m.seq)
		if item.cfg.Name == "" {
			item.cfg.Name = fmt.Sprintf("导入设备 #%d", m.seq)
		}
		ms := &managedSimulator{
			id:        id,
			createdAt: time.Now().UTC(),
			cfg:       item.cfg,
			inst:      item.inst,
		}
		m.items[id] = ms
		m.order = append(m.order, id)
		created = append(created, ms)
	}
	m.mu.Unlock()

	for _, old := range oldInsts {
		old.Stop()
	}
	for i, ms := range created {
		if items[i].autoStart {
			_ = ms.inst.Start(m.baseCtx)
		}
	}
	m.notify()

	summaries := make([]SimulatorSummaryReply, 0, len(created))
	for _, ms := range created {
		summaries = append(summaries, summarize(ms))
	}
	return ActionReply{
		Message: fmt.Sprintf("成功导入 %d 台模拟器", len(created)),
		Created: len(created),
		Items:   summaries,
	}, nil
}

func (m *Manager) nextBoardIDLocked() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	maxVal, _ := parseBoardNumber("5348240514082651")
	for _, ms := range m.items {
		if v, ok := parseBoardNumber(ms.cfg.BoardID); ok && v.Cmp(maxVal) > 0 {
			maxVal = v
		}
	}
	next := new(big.Int).Add(maxVal, big.NewInt(1))
	s := next.String()
	if len(s) >= 16 {
		return s[:16]
	}
	return strings.Repeat("0", 16-len(s)) + s
}

func (m *Manager) nextBoardAfter(cur string) string {
	m.mu.RLock()
	used := make(map[string]struct{}, len(m.items))
	for _, ms := range m.items {
		used[ms.cfg.BoardID] = struct{}{}
	}
	m.mu.RUnlock()

	base, ok := parseBoardNumber(cur)
	if !ok {
		base, _ = parseBoardNumber(devBoardID1)
	}
	for i := int64(1); i <= 10000; i++ {
		cand := new(big.Int).Add(base, big.NewInt(i))
		s := cand.String()
		if len(s) > 16 {
			break
		}
		padded := strings.Repeat("0", 16-len(s)) + s
		if _, exists := used[padded]; !exists {
			return padded
		}
	}
	return cur
}

func parseBoardNumber(s string) (*big.Int, bool) {
	if len(s) != 16 {
		return nil, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return nil, false
		}
	}
	n, ok := new(big.Int).SetString(s, 10)
	return n, ok
}

func normalizeCreateConfig(req CreateSimulatorRequest) (SimulatorConfig, error) {
	def := dc589.DefaultOptions()
	protocol := strings.TrimSpace(req.Protocol)
	if protocol == "" {
		protocol = ProtocolDC589
	}
	if protocol != ProtocolDC589 {
		return SimulatorConfig{}, fmt.Errorf("不支持的设备协议: %s", protocol)
	}
	cfg := SimulatorConfig{
		Name:                  strings.TrimSpace(req.Name),
		Protocol:              protocol,
		Gateway:               strings.TrimSpace(req.Gateway),
		BoardID:               strings.TrimSpace(req.BoardID),
		HardwareVersion:       req.HardwareVersion,
		SoftwareID:            req.SoftwareID,
		SoftwareVersion:       req.SoftwareVersion,
		ModuleID:              req.ModuleID,
		SIM:                   req.SIM,
		Signal:                req.Signal,
		Ports:                 req.Ports,
		HeartbeatSeconds:      req.HeartbeatSeconds,
		Scenario:              strings.TrimSpace(req.Scenario),
		ReconnectAfterSeconds: req.ReconnectAfterSeconds,
		FaultAfterSeconds:     req.FaultAfterSeconds,
		PowerDeciwatts:        req.PowerDeciwatts,
	}
	if cfg.Gateway == "" {
		cfg.Gateway = def.Gateway
	}
	if cfg.BoardID == "" {
		cfg.BoardID = def.BoardID
	}
	if cfg.HardwareVersion == "" {
		cfg.HardwareVersion = def.HardwareVersion
	}
	if cfg.SoftwareID == "" {
		cfg.SoftwareID = def.SoftwareID
	}
	if cfg.SoftwareVersion == 0 {
		cfg.SoftwareVersion = def.SoftwareVersion
	}
	if cfg.ModuleID == "" {
		cfg.ModuleID = def.ModuleID
	}
	if cfg.SIM == "" {
		cfg.SIM = def.SIM
	}
	if cfg.Signal == 0 {
		cfg.Signal = def.Signal
	}
	if cfg.Ports == 0 {
		cfg.Ports = def.Ports
	}
	if cfg.HeartbeatSeconds == 0 {
		cfg.HeartbeatSeconds = def.HeartbeatSeconds
	}
	if cfg.Scenario == "" {
		cfg.Scenario = def.Scenario
	}
	if cfg.ReconnectAfterSeconds == 0 {
		cfg.ReconnectAfterSeconds = def.ReconnectAfterSeconds
	}
	if cfg.FaultAfterSeconds == 0 {
		cfg.FaultAfterSeconds = def.FaultAfterSeconds
	}
	if cfg.PowerDeciwatts == 0 {
		cfg.PowerDeciwatts = def.PowerDeciwatts
	}
	return cfg, cfg.ToDC589Options().Validate()
}

func normalizeUpdateConfig(req UpdateSimulatorRequest, fallback SimulatorConfig) (SimulatorConfig, error) {
	protocol := strings.TrimSpace(req.Protocol)
	if protocol == "" {
		protocol = fallback.Protocol
	}
	if protocol != ProtocolDC589 {
		return SimulatorConfig{}, fmt.Errorf("不支持的设备协议: %s", protocol)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = fallback.Name
	}
	cfg := SimulatorConfig{
		Name:                  name,
		Protocol:              protocol,
		Gateway:               strings.TrimSpace(req.Gateway),
		BoardID:               strings.TrimSpace(req.BoardID),
		HardwareVersion:       req.HardwareVersion,
		SoftwareID:            req.SoftwareID,
		SoftwareVersion:       req.SoftwareVersion,
		ModuleID:              req.ModuleID,
		SIM:                   req.SIM,
		Signal:                req.Signal,
		Ports:                 req.Ports,
		HeartbeatSeconds:      req.HeartbeatSeconds,
		Scenario:              strings.TrimSpace(req.Scenario),
		ReconnectAfterSeconds: req.ReconnectAfterSeconds,
		FaultAfterSeconds:     req.FaultAfterSeconds,
		PowerDeciwatts:        req.PowerDeciwatts,
	}
	return cfg, cfg.ToDC589Options().Validate()
}

func summarize(ms *managedSimulator) SimulatorSummaryReply {
	snap := ms.inst.Snapshot()
	faultPorts := 0
	for _, p := range snap.Ports {
		if p.Fault != 0 {
			faultPorts++
		}
	}
	return SimulatorSummaryReply{
		ID:                  ms.id,
		Name:                ms.cfg.Name,
		Protocol:            ms.cfg.Protocol,
		Gateway:             ms.cfg.Gateway,
		BoardID:             ms.cfg.BoardID,
		Ports:               ms.cfg.Ports,
		Running:             ms.inst.Running(),
		Online:              snap.Online,
		Registered:          snap.Registered,
		TimeSynced:          snap.TimeSynced,
		HeartbeatConfirmed:  snap.HeartbeatConfirmed,
		Scenario:            snap.Scenario,
		ActiveChargingCount: len(snap.Charging),
		FaultPortCount:      faultPorts,
		PendingCount:        snap.PendingStarts + snap.PendingEnds + snap.PendingFaults,
		LastError:           snap.LastError,
		CreatedAt:           ms.createdAt.Format(time.RFC3339),
	}
}

func summarizeFromDetail(d SimulatorDetailReply) SimulatorSummaryReply {
	faultPorts := 0
	for _, p := range d.State.Ports {
		if p.Fault != 0 {
			faultPorts++
		}
	}
	return SimulatorSummaryReply{
		ID:                  d.ID,
		Name:                d.Name,
		Protocol:            d.Config.Protocol,
		Gateway:             d.Config.Gateway,
		BoardID:             d.Config.BoardID,
		Ports:               d.Config.Ports,
		Running:             d.Running,
		Online:              d.State.Online,
		Registered:          d.State.Registered,
		TimeSynced:          d.State.TimeSynced,
		HeartbeatConfirmed:  d.State.HeartbeatConfirmed,
		Scenario:            d.State.Scenario,
		ActiveChargingCount: len(d.State.Charging),
		FaultPortCount:      faultPorts,
		PendingCount:        d.State.PendingStarts + d.State.PendingEnds + d.State.PendingFaults,
		LastError:           d.State.LastError,
		CreatedAt:           d.CreatedAt,
	}
}

func buildDetail(id string, createdAt time.Time, cfg SimulatorConfig, inst *dc589.Instance, includeFrames bool) SimulatorDetailReply {
	return SimulatorDetailReply{
		ID:        id,
		Name:      cfg.Name,
		Running:   inst.Running(),
		CreatedAt: createdAt.Format(time.RFC3339),
		Config:    cfg,
		State:     inst.Snapshot(),
		Logs:      inst.Logs(includeFrames),
	}
}

// ParsePositivePort 将路径或查询中的字符串解析为合法 1..20 端口号（供辅助测试或工具使用）。
func ParsePositivePort(raw string) (uint8, error) {
	v, err := strconv.ParseUint(raw, 10, 8)
	if err != nil || v == 0 || v > 20 {
		return 0, errors.New("端口号无效")
	}
	return uint8(v), nil
}
