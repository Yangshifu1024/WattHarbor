package dc589

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"wattharbor/internal/protocol/dc589"
)

// Identity 保存注册和心跳上报使用的板身份字段（JSON 拼写沿用旧快照）。
type Identity struct {
	BoardID         string `json:"BoardID"`
	HardwareVersion string `json:"HardwareVersion"`
	SoftwareID      string `json:"SoftwareID"`
	SoftwareVersion uint16 `json:"SoftwareVersion"`
	ModuleID        string `json:"ModuleID"`
	SIM             string `json:"SIM"`
	Signal          uint8  `json:"Signal"`
}

// Wire 将持有的设备身份转换为纯协议编解码结构。
func (id Identity) Wire() dc589.DeviceIdentity {
	return dc589.DeviceIdentity{
		BoardID:         id.BoardID,
		HardwareVersion: id.HardwareVersion,
		SoftwareID:      id.SoftwareID,
		SoftwareVersion: id.SoftwareVersion,
		ModuleID:        id.ModuleID,
		SIM:             id.SIM,
		Signal:          id.Signal,
	}
}

// wireFrameBytes 用十进制整数数组序列化原始报文字节，保持与检查点测试的字节级一致。
type wireFrameBytes []byte

func (w wireFrameBytes) MarshalJSON() ([]byte, error) {
	vals := make([]uint16, len(w))
	for i, b := range w {
		vals[i] = uint16(b)
	}
	return json.Marshal(vals)
}

func (w *wireFrameBytes) UnmarshalJSON(data []byte) error {
	var vals []uint8
	if err := json.Unmarshal(data, &vals); err == nil {
		*w = vals
		return nil
	}
	// 兼容可能被序列化为数字数组之外的格式回退
	var nums []uint16
	if err := json.Unmarshal(data, &nums); err != nil {
		return err
	}
	out := make([]byte, len(nums))
	for i, n := range nums {
		if n > 255 {
			return fmt.Errorf("字节值越界: %d", n)
		}
		out[i] = byte(n)
	}
	*w = out
	return nil
}

// completedTuple 以 (port, order_bytes) JSON 二元数组保持检查点兼容。
type completedTuple struct {
	Port  uint8
	Order [8]uint8
}

func (c completedTuple) MarshalJSON() ([]byte, error) {
	ord := make([]uint16, 8)
	for i, b := range c.Order {
		ord[i] = uint16(b)
	}
	return json.Marshal([]any{c.Port, ord})
}

func (c *completedTuple) UnmarshalJSON(data []byte) error {
	var pair [2]json.RawMessage
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	if err := json.Unmarshal(pair[0], &c.Port); err != nil {
		return err
	}
	var ord []uint16
	if err := json.Unmarshal(pair[1], &ord); err != nil || len(ord) != 8 {
		return errors.New("completed 订单号长度无效")
	}
	for i, v := range ord {
		if v > 255 {
			return fmt.Errorf("completed 字节越界: %d", v)
		}
		c.Order[i] = uint8(v)
	}
	return nil
}

// savedQuota 用与原检查点一致的对象结构序列化自然停止额度。
type savedQuota struct {
	Duration  *savedDuration `json:"duration,omitempty"`
	EnergyMwh *uint32        `json:"energy_mwh,omitempty"`
}

type savedDuration struct {
	Secs  int64 `json:"secs"`
	Nanos int32 `json:"nanos"`
}

func toSavedDuration(d time.Duration) savedDuration {
	secs := int64(d / time.Second)
	nanos := int32(d % time.Second)
	return savedDuration{Secs: secs, Nanos: nanos}
}

func (d savedDuration) duration() time.Duration {
	return time.Duration(d.Secs)*time.Second + time.Duration(d.Nanos)
}

func (d *savedDuration) UnmarshalJSON(data []byte) error {
	// 既支持 {secs, nanos} 对象，也支持 [secs, nanos] 数组或整数纳秒
	var obj struct {
		Secs  int64 `json:"secs"`
		Nanos int32 `json:"nanos"`
	}
	if err := json.Unmarshal(data, &obj); err == nil {
		d.Secs = obj.Secs
		d.Nanos = obj.Nanos
		return nil
	}
	var arr [2]int64
	if err := json.Unmarshal(data, &arr); err == nil {
		d.Secs = arr[0]
		d.Nanos = int32(arr[1])
		return nil
	}
	var ns int64
	if err := json.Unmarshal(data, &ns); err != nil {
		return err
	}
	*d = toSavedDuration(time.Duration(ns))
	return nil
}

// SavedCharge 保存单笔活动订单在检查点时刻的授权、已用时间与高精度能量。
type SavedCharge struct {
	Authorization Authorization  `json:"authorization"`
	Quota         savedQuota     `json:"quota"`
	StartedAt     time.Time      `json:"started_at"`
	Elapsed       savedDuration  `json:"elapsed"`
	Energy        string         `json:"energy"`
	Peak          uint16         `json:"peak"`
	Band          uint8          `json:"band"`
	RemovedFor    *savedDuration `json:"removed_for,omitempty"`
	FloatingFor   *savedDuration `json:"floating_for,omitempty"`
}

func (sc *SavedCharge) UnmarshalJSON(data []byte) error {
	type alias struct {
		Authorization Authorization   `json:"authorization"`
		Quota         savedQuota      `json:"quota"`
		StartedAt     time.Time       `json:"started_at"`
		Elapsed       savedDuration   `json:"elapsed"`
		Energy        json.RawMessage `json:"energy"`
		Peak          uint16          `json:"peak"`
		Band          uint8           `json:"band"`
		RemovedFor    *savedDuration  `json:"removed_for"`
		FloatingFor   *savedDuration  `json:"floating_for"`
	}
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	sc.Authorization = a.Authorization
	sc.Quota = a.Quota
	sc.StartedAt = a.StartedAt
	sc.Elapsed = a.Elapsed
	sc.Peak = a.Peak
	if a.Band == 0 {
		sc.Band = 1
	} else {
		sc.Band = a.Band
	}
	sc.RemovedFor = a.RemovedFor
	sc.FloatingFor = a.FloatingFor
	// 支持数字形式 u128 和字符串形式
	raw := strings.TrimSpace(string(a.Energy))
	if raw == "" || raw == "null" {
		sc.Energy = "0"
	} else if strings.HasPrefix(raw, `"`) {
		if err := json.Unmarshal(a.Energy, &sc.Energy); err != nil {
			return err
		}
	} else {
		sc.Energy = raw
	}
	return nil
}

// SavedBoard 描述磁盘上的完整模拟板状态检查点。
type SavedBoard struct {
	Version              uint8            `json:"version"`
	Identity             Identity         `json:"identity"`
	SavedAt              time.Time        `json:"saved_at"`
	Ports                []PortReply      `json:"ports"`
	Active               []SavedCharge    `json:"active"`
	Completed            []completedTuple `json:"completed"`
	Sensors              Sensors          `json:"sensors"`
	Cards                Cards            `json:"cards"`
	RawConfig            *wireFrameBytes  `json:"raw_config,omitempty"`
	RemovePowerDeciwatts uint16           `json:"remove_power_deciwatts"`
	Pending              []wireFrameBytes `json:"pending"`
}

// UnmarshalJSON 初始化非零默认值，兼容缺少可选字段的旧版检查点文件。
func (sb *SavedBoard) UnmarshalJSON(data []byte) error {
	type rawSavedBoard SavedBoard
	aux := rawSavedBoard{
		Sensors: DefaultSensors(),
		Cards:   DefaultCards(),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*sb = SavedBoard(aux)
	if sb.Active == nil {
		sb.Active = []SavedCharge{}
	}
	if sb.Completed == nil {
		sb.Completed = []completedTuple{}
	}
	if sb.Pending == nil {
		sb.Pending = []wireFrameBytes{}
	}
	if sb.Cards.Statuses == nil {
		sb.Cards.Statuses = make(map[uint32]CardStatus)
	}
	return nil
}

// SaveError 标志检查点落盘失败，设备主循环收到后应直接退出，防止未落盘前应答平台。
type SaveError struct {
	Err error
}

func (e *SaveError) Error() string {
	return fmt.Sprintf("保存模拟器状态失败：%v", e.Err)
}

func (e *SaveError) Unwrap() error { return e.Err }

// StateFile 管理状态文件及相邻独占 `.lock` 文件句柄。
type StateFile struct {
	path string
	mu   sync.Mutex
	lock *os.File
}

// OpenStateFile 创建或打开相邻 `.lock` 文件并取得排他锁。
func OpenStateFile(path string) (*StateFile, error) {
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开模拟器状态锁失败: %w", err)
	}
	if err := acquireFileLock(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &StateFile{path: path, lock: f}, nil
}

// Close 释放状态文件锁句柄。
func (sf *StateFile) Close() error {
	if sf == nil || sf.lock == nil {
		return nil
	}
	err := sf.lock.Close()
	sf.lock = nil
	return err
}

// Load 读取正式状态文件；文件不存在时返回 nil。
func (sf *StateFile) Load() (*SavedBoard, error) {
	raw, err := os.ReadFile(sf.path)
	if err == nil {
		var saved SavedBoard
		if err := json.Unmarshal(raw, &saved); err != nil {
			return nil, fmt.Errorf("读取模拟器状态失败: %w", err)
		}
		return &saved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("打开模拟器状态文件失败: %w", err)
	}
	return nil, nil
}

// Save 将状态通过同目录临时文件刷盘后原子替换正式状态路径。
func (sf *StateFile) Save(state *SavedBoard) error {
	sf.mu.Lock()
	defer sf.mu.Unlock()

	if err := writeCheckpoint(sf.path, state); err != nil {
		return &SaveError{Err: err}
	}
	return nil
}

func writeCheckpoint(path string, state *SavedBoard) error {
	dir := filepath.Dir(path)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, ".simulator-state-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时状态文件失败: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	payload, err := json.Marshal(state)
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("序列化模拟器状态失败: %w", err)
	}
	payload = append(payload, '\n')
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("同步临时状态文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	const maxAttempts = 10
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := os.Rename(tmpName, path); err == nil {
			cleanup = false
			break
		} else if attempt+1 < maxAttempts && !isDir(path) {
			time.Sleep(10 * time.Millisecond)
		} else {
			return fmt.Errorf("替换模拟器状态文件失败: %w", err)
		}
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("同步状态目录失败: %w", err)
	}
	return nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// CaptureBoard 冻结当前时刻的模拟板身份、订单、传感器、参数及所有待确认帧。
func CaptureBoard(id Identity, charging *Charging, health *Health, cards *Cards, settings Settings, now, wall time.Time) (*SavedBoard, error) {
	activePorts := charging.sortedActivePorts()
	active := make([]SavedCharge, 0, len(activePorts))
	for _, port := range activePorts {
		a := charging.Active[port]
		elapsed := a.elapsed(now)
		energy := a.energyAt(charging.effectivePower(port), elapsed)
		var quota savedQuota
		if a.Quota.IsEnergy {
			v := a.Quota.EnergyMwh
			quota.EnergyMwh = &v
		} else {
			d := toSavedDuration(a.Quota.Duration)
			quota.Duration = &d
		}
		var remFor, fltFor *savedDuration
		if a.Detection.removedSince != nil {
			d := elapsed - *a.Detection.removedSince
			if d < 0 {
				d = 0
			}
			sd := toSavedDuration(d)
			remFor = &sd
		}
		if a.Detection.floatingSince != nil {
			d := elapsed - *a.Detection.floatingSince
			if d < 0 {
				d = 0
			}
			sd := toSavedDuration(d)
			fltFor = &sd
		}
		active = append(active, SavedCharge{
			Authorization: a.Authorization,
			Quota:         quota,
			StartedAt:     a.StartedAt,
			Elapsed:       toSavedDuration(elapsed),
			Energy:        energy.String(),
			Peak:          a.Peak,
			Band:          a.Band,
			RemovedFor:    remFor,
			FloatingFor:   fltFor,
		})
	}
	completed := make([]completedTuple, 0, len(charging.Completed))
	for k := range charging.Completed {
		completed = append(completed, completedTuple{Port: k.Port, Order: k.Order})
	}
	sort.Slice(completed, func(i, j int) bool {
		if completed[i].Port != completed[j].Port {
			return completed[i].Port < completed[j].Port
		}
		for b := 0; b < 8; b++ {
			if completed[i].Order[b] != completed[j].Order[b] {
				return completed[i].Order[b] < completed[j].Order[b]
			}
		}
		return false
	})

	pending := make([]wireFrameBytes, 0)
	for _, port := range charging.sortedPendingPorts() {
		raw, err := dc589.Encode(charging.Pending[port].Frame)
		if err != nil {
			return nil, err
		}
		pending = append(pending, wireFrameBytes(raw))
	}
	for _, port := range charging.sortedPendingStartPorts() {
		raw, err := dc589.Encode(charging.PendingStart[port].Frame)
		if err != nil {
			return nil, err
		}
		pending = append(pending, wireFrameBytes(raw))
	}
	faultPorts := make([]uint8, 0, len(health.Faults.Queues))
	for p := range health.Faults.Queues {
		faultPorts = append(faultPorts, p)
	}
	sort.Slice(faultPorts, func(i, j int) bool { return faultPorts[i] < faultPorts[j] })
	for _, p := range faultPorts {
		for _, f := range health.Faults.Queues[p].Frames {
			raw, err := dc589.Encode(f)
			if err != nil {
				return nil, err
			}
			pending = append(pending, wireFrameBytes(raw))
		}
	}

	portsCopy := make([]PortReply, len(charging.Ports))
	copy(portsCopy, charging.Ports)
	cardsCopy := Cards{
		DebitTenths: cards.DebitTenths,
		Statuses:    make(map[uint32]CardStatus, len(cards.Statuses)),
	}
	for k, v := range cards.Statuses {
		cardsCopy.Statuses[k] = v
	}
	rawParamBytes := settings.Parameters.Bytes()
	rawCfg := wireFrameBytes(rawParamBytes[:])

	return &SavedBoard{
		Version:              1,
		Identity:             id,
		SavedAt:              wall.UTC(),
		Ports:                portsCopy,
		Active:               active,
		Completed:            completed,
		Sensors:              health.Sensors,
		Cards:                cardsCopy,
		RawConfig:            &rawCfg,
		RemovePowerDeciwatts: settings.RemovePowerDeciwatts,
		Pending:              pending,
	}, nil
}

// Restore 校验身份和端口归属后，将检查点状态恢复到模拟板结构（停机时长计入经过时间但无额外能量）。
func (sb *SavedBoard) Restore(boardID string, charging *Charging, now, wall time.Time) (Identity, Health, Cards, Settings, error) {
	if sb.Version != 1 {
		return Identity{}, Health{}, Cards{}, Settings{}, fmt.Errorf("不支持的模拟器状态版本 %d", sb.Version)
	}
	if sb.Identity.BoardID != boardID {
		return Identity{}, Health{}, Cards{}, Settings{}, errors.New("模拟器状态属于另一块板")
	}
	if len(sb.Ports) != len(charging.Ports) {
		return Identity{}, Health{}, Cards{}, Settings{}, errors.New("状态文件端口数量与启动参数不一致")
	}
	if sb.RemovePowerDeciwatts == dc589.PowerControlFailure {
		return Identity{}, Health{}, Cards{}, Settings{}, errors.New("状态文件移除功率使用了失败标记")
	}
	var params dc589.Parameters
	var err error
	if sb.RawConfig != nil {
		params, err = dc589.DecodeParameters([]byte(*sb.RawConfig))
	} else {
		tbl := dc589.DefaultConfigTable()
		tbl.TemperatureGuard = sb.Sensors.TemperatureGuard
		tbl.CardAmountCents = uint16(sb.Cards.DebitTenths) * 10
		params, err = dc589.ParametersFromTable(tbl)
	}
	if err != nil {
		return Identity{}, Health{}, Cards{}, Settings{}, fmt.Errorf("恢复主板参数失败: %w", err)
	}
	settings := Settings{
		Parameters:           params,
		RemovePowerDeciwatts: sb.RemovePowerDeciwatts,
	}
	for _, pv := range sb.Ports {
		if pv.Fault != 0 && pv.Fault != 3 && pv.Fault != 4 {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("状态文件端口故障码无效")
		}
	}
	health := DefaultHealth()
	health.Sensors = sb.Sensors
	cards := sb.Cards
	if cards.Statuses == nil {
		cards.Statuses = make(map[uint32]CardStatus)
	}
	settings.Apply(&health.Sensors, &cards)
	if !health.Sensors.Valid() {
		return Identity{}, Health{}, Cards{}, Settings{}, errors.New("状态文件传感器读数或配置无效")
	}

	downtime := wall.Sub(sb.SavedAt)
	if downtime < 0 {
		downtime = 0
	}
	rules := newChargingRules(settings)
	active := make(map[uint8]*ActiveCharge, len(sb.Active))
	pending := make(map[uint8]*PendingReport)
	pendingStart := make(map[uint8]*PendingReport)
	completed := make(map[completedOrderKey]struct{}, len(sb.Completed))

	for _, item := range sb.Completed {
		if _, ok := charging.portIndex(item.Port); !ok || !dc589.IsBCDOrder(item.Order) {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("已完成订单记录非法")
		}
		completed[completedOrderKey{Port: item.Port, Order: item.Order}] = struct{}{}
	}
	for _, saved := range sb.Active {
		port := saved.Authorization.Port
		if _, ok := charging.portIndex(port); !ok || !saved.Authorization.valid() {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("活动订单授权非法")
		}
		if saved.Band < 1 || saved.Band > 5 {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("活动订单档位非法")
		}
		if (saved.Quota.EnergyMwh != nil) != saved.Authorization.byEnergy() ||
			(saved.Quota.EnergyMwh != nil && saved.Quota.Duration != nil) ||
			(saved.Quota.EnergyMwh == nil && saved.Quota.Duration == nil) {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("活动订单额度模式不一致")
		}
		yr := saved.StartedAt.In(dc589.BeijingLocation).Year()
		if yr < 2000 || yr > 2099 {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("活动订单启动日期超出 DC589 范围")
		}
		if saved.Authorization.isRemote() {
			if _, dup := completed[completedOrderKey{Port: port, Order: saved.Authorization.Number}]; dup {
				return Identity{}, Health{}, Cards{}, Settings{}, errors.New("同一订单同时标记为活动和已完成")
			}
		}
		if _, dup := active[port]; dup {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("同一端口存在多个活动订单")
		}
		energy, ok := new(big.Int).SetString(saved.Energy, 10)
		if !ok || energy.Sign() < 0 {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("活动订单能量字段非法")
		}
		savedElapsed := saved.Elapsed.duration()
		elapsed := savedElapsed + downtime
		var det detection
		if saved.RemovedFor != nil {
			d := saved.RemovedFor.duration()
			if d > savedElapsed {
				d = savedElapsed
			}
			since := elapsed - d
			det.removedSince = &since
		}
		if saved.FloatingFor != nil {
			d := saved.FloatingFor.duration()
			if d > savedElapsed {
				d = savedElapsed
			}
			since := elapsed - d
			det.floatingSince = &since
		}
		phys := sb.Ports[port-1]
		det.update(elapsed, phys.EffectivePower(), phys.Connected, rules)
		var q Quota
		if saved.Quota.EnergyMwh != nil {
			q = Quota{IsEnergy: true, EnergyMwh: *saved.Quota.EnergyMwh}
		} else {
			q = Quota{Duration: saved.Quota.Duration.duration()}
		}
		active[port] = &ActiveCharge{
			Authorization:   saved.Authorization,
			Quota:           q,
			StartedAt:       saved.StartedAt,
			Anchor:          now,
			ElapsedAtAnchor: elapsed,
			MeasuredUntil:   elapsed,
			Energy:          energy,
			Peak:            saved.Peak,
			Band:            saved.Band,
			Detection:       det,
		}
	}

	for _, raw := range sb.Pending {
		frame, err := dc589.Decode([]byte(raw))
		if err != nil {
			return Identity{}, Health{}, Cards{}, Settings{}, fmt.Errorf("待确认报文损坏: %w", err)
		}
		if frame.Command == dc589.CmdLocalStart {
			port, err := dc589.LocalStartPort(frame)
			if err != nil {
				return Identity{}, Health{}, Cards{}, Settings{}, err
			}
			if _, ok := charging.portIndex(port); !ok {
				return Identity{}, Health{}, Cards{}, Settings{}, errors.New("待确认 B4 端口无效")
			}
			if _, dup := pendingStart[port]; dup {
				return Identity{}, Health{}, Cards{}, Settings{}, errors.New("同一端口存在多份待确认 B4")
			}
			pendingStart[port] = &PendingReport{Frame: frame}
			continue
		}
		if frame.Command == dc589.CmdFault {
			port, err := dc589.FaultPort(frame)
			if err != nil {
				return Identity{}, Health{}, Cards{}, Settings{}, err
			}
			if port != 0xff {
				if _, ok := charging.portIndex(port); !ok {
					return Identity{}, Health{}, Cards{}, Settings{}, errors.New("待确认 C0 端口无效")
				}
			}
			if err := health.Faults.Push(frame); err != nil {
				return Identity{}, Health{}, Cards{}, Settings{}, err
			}
			continue
		}
		port, order, err := endIdentity(frame)
		if err != nil {
			return Identity{}, Health{}, Cards{}, Settings{}, err
		}
		if frame.Data[29] == 2 || frame.Data[29] == 3 {
			completed[completedOrderKey{Port: port, Order: order}] = struct{}{}
		}
		if _, ok := charging.portIndex(port); !ok || active[port] != nil {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("待确认报文端口无效或正在充电")
		}
		if _, dup := pending[port]; dup {
			return Identity{}, Health{}, Cards{}, Settings{}, errors.New("同一端口存在多份待确认 BB")
		}
		pending[port] = &PendingReport{Frame: frame}
	}

	charging.Ports = sb.Ports
	charging.Rules = rules
	charging.Active = active
	charging.Completed = completed
	charging.Pending = pending
	charging.PendingStart = pendingStart
	return sb.Identity, health, cards, settings, nil
}

func endIdentity(frame dc589.Frame) (uint8, [8]uint8, error) {
	if frame.Command != 0xbb || frame.Session != ([6]byte{}) || len(frame.Data) != 44 {
		return 0, [8]uint8{}, errors.New("状态文件包含不支持的待确认报文")
	}
	port := frame.Data[1]
	var order [8]uint8
	copy(order[:], frame.Data[2:10])
	if port == 0 || !dc589.IsBCDOrder(order) {
		return 0, [8]uint8{}, errors.New("BB 端口或订单号无效")
	}
	return port, order, nil
}
