use std::collections::{BTreeMap, HashSet};

use clap::ValueEnum;
use protocol_dc589::{
    ChargeEndReport, Frame, FrameError, PortChargeReport, PortMeter, StartCommand, charge_end,
    charge_end_ack, local_start_ack, local_start_report, single_port_reply, start_command,
    start_reply, stop_command, stop_reply,
};
use serde::{Deserialize, Serialize};
use time::OffsetDateTime;
use tokio::time::{Duration, Instant};

use super::cards::Cards;
use super::control::{ChargeView, PortView, Snapshot};
use super::health::Sensors;
use super::settings::Settings;
pub(super) mod state;
mod tuning;
use tuning::{ChargingRules, Detection};

/// 1 mWh 等于 36 个 0.1 W·s。使用纳秒累积保留调功率和插拔发生时的分秒余量。
const DECIWATT_NANOS_PER_MWH: u128 = 36 * NANOS_PER_SECOND;
/// 一秒包含的纳秒数。
const NANOS_PER_SECOND: u128 = 1_000_000_000;
/// DC589 用两字节分钟和一字节秒余数，超过该数值时计量字段饱和。
const MAX_WIRE_SECONDS: u64 = u16::MAX as u64 * 60 + 59;

/// 与现有 Go 模拟器共用的场景名。
#[derive(Clone, Copy, Eq, PartialEq, ValueEnum)]
pub(super) enum Scenario {
    /// 以 B7 授权时间或电量为准，自然结束。
    ByTime,
    /// 以 B7 授权时间或电量为准，自然结束。
    ByEnergy,
    /// 授权额度用尽后继续运行，保留设备侧停机检测。
    StopOnCommand,
    /// 用 B8 明确拒绝启动。
    RejectStart,
    /// 启动后定时上报故障并结束订单。
    Fault,
    /// 注册、发送校时请求后停止发送，供网关读超时联调。
    Silent,
    /// 按指定周期断开并重新注册，保留活动订单。
    Reconnect,
}

/// 模拟板上的活动充电、已完成订单和待确认结束帧。该状态在 TCP 重连间保留。
pub(super) struct Charging {
    /// 每个端口的插接与配置功率，下标等于端口编号减一。
    ports: Vec<PortView>,
    /// 设备行为场景。
    pub(super) scenario: Scenario,
    /// 当前影响额度与停机的主板参数。
    rules: ChargingRules,
    /// 以端口号索引的充电记录。
    active: BTreeMap<u8, ActiveCharge>,
    /// 同一端口已结束的原始设备订单号用于拒绝迟到 START。
    completed: HashSet<(u8, [u8; 8])>,
    /// BC 只包含端口号，所以每个端口至多有一条尚未确认的 BB。
    pub(super) pending: BTreeMap<u8, PendingReport>,
    /// 端口的待确认 B4。B5 只含端口号，每端口至多一条。
    pub(super) pending_start: BTreeMap<u8, PendingReport>,
}

/// 待确认的原始设备报告及当前连接的投递状态。
pub(super) struct PendingReport {
    /// 重连时重发相同的字节。
    pub(super) frame: Frame,
    /// 报告在当前连接发送的时刻。未发送或即将重连时为空。
    pub(super) sent_at: Option<Instant>,
}

/// 本地充电控制请求。
pub(super) struct LocalStart {
    /// 端口编号。
    pub(super) port: u8,
    /// 0 投币、1 离线卡、4 免费按键。
    pub(super) consumer: u8,
    /// 卡号，非卡模式可填零。
    pub(super) card: u32,
    /// 本地额度，零时采用板配置。
    pub(super) quantity: u16,
}

/// 正在充电的端口及其原始授权。
struct ActiveCharge {
    /// 启动命令中用于匹配重复授权和充电结束的身份字段。
    authorization: Authorization,
    /// 设备按此额度自然结束。
    quota: Quota,
    /// 校时后的启动时间，编码 BB 时使用。
    started_at: OffsetDateTime,
    /// 当前进程的单调计时锚点。
    anchor: Instant,
    /// 到锚点时自订单启动的时间，包含进程停机时间。
    elapsed_at_anchor: Duration,
    /// 最近一次结清能量的订单时长，进程恢复时推进到恢复点。
    measured_until: Duration,
    /// 截至 `measured_until` 的能量，单位 0.1 W·ns。
    energy: u128,
    /// 充电期间见到的最高功率，单位 0.1 W，用于结束档位。
    peak: u16,
    /// 当前档位，只有普通时长、电量模式可以升档。
    band: u8,
    /// 连续低功率及移除检测的时钟。
    detection: Detection,
}

/// 用于匹配设备订单的 B7 授权字段。重复下发只保留首次额度。
#[derive(Clone, Debug, Deserialize, Eq, PartialEq, Serialize)]
struct Authorization {
    /// 1 开始的端口号。
    port: u8,
    /// 设备分配的八字节 BCD 订单号。
    number: [u8; 8],
    /// B7 充电模式。
    mode: u8,
    /// 2 为扫码，3 为在线卡。
    consumer: u8,
    /// 在线卡号，扫码时为零。
    card: u32,
}

/// 原授权额度或 Go 状态文件中保存的调整后额度。
#[derive(Clone, Copy, Debug, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum Quota {
    /// 从原订单启动起计的停止时长。
    Duration(Duration),
    /// 累计交付阈值，单位 mWh。
    EnergyMwh(u32),
}

impl Charging {
    /// 建立给定端口数、输出功率和场景的空闲充电状态。
    pub(super) fn new(ports: u8, power: u16, scenario: Scenario) -> Self {
        Self {
            ports: vec![
                PortView {
                    connected: true,
                    power_deciwatts: power,
                    fault: 0,
                    present_card: 0,
                };
                usize::from(ports)
            ],
            scenario,
            rules: ChargingRules::from(&Settings::default()),
            active: BTreeMap::new(),
            completed: HashSet::new(),
            pending: BTreeMap::new(),
            pending_start: BTreeMap::new(),
        }
    }

    /// 回复 B7，返回帧和是否新增了实际充电。重复启动保持首次的时间与授权。
    pub(super) fn start(
        &mut self,
        frame: &Frame,
        now: Instant,
        at: OffsetDateTime,
    ) -> (Frame, bool) {
        let Ok(command) = start_command(frame) else {
            return (
                start_reply(frame.session, 2, frame.data.first().copied().unwrap_or(0)),
                false,
            );
        };
        let port = command.port;
        let authorization = Authorization::from(&command);
        // BC 无法区分同一端口的两笔订单，确认旧 BB 之前只能拒绝新的 B7。
        let Some(index) = self.port_index(port) else {
            return (start_reply(frame.session, 3, port), false);
        };
        let result = if self.ports[index].fault != 0 || self.scenario == Scenario::RejectStart {
            1
        } else if !authorization.valid()
            || !authorization.is_remote()
            || command.quantity == 0
            || self.pending.contains_key(&port)
            || self.completed.contains(&(port, command.order))
        {
            2
        } else if let Some(active) = self.active.get(&port) {
            // Go 实现按原订单号、模式、卡和消费类型识别重发，保留第一次授权数量。
            u8::from(active.authorization != authorization) * 2
        } else {
            let quota = if authorization.by_energy() {
                Quota::EnergyMwh(u32::from(command.quantity) * 1000)
            } else {
                Quota::Duration(Duration::from_secs(u64::from(command.quantity) * 60))
            };
            let active = self.new_charge(authorization, quota, index, now, at);
            self.active.insert(port, active);
            return (start_reply(frame.session, 0, port), true);
        };
        (start_reply(frame.session, result, port), false)
    }

    /// 启动本地订单并冻结待确认 B4。忙碌、故障或存在同端口未确认报告时拒绝。
    pub(super) fn start_local(
        &mut self,
        input: LocalStart,
        now: Instant,
        at: OffsetDateTime,
        settings: &Settings,
    ) -> Result<(), String> {
        let port = input.port;
        let index = self
            .port_index(port)
            .ok_or_else(|| "端口号越界".to_owned())?;
        if !matches!(input.consumer, 0 | 1 | 4) {
            return Err("本地启动的消费类型必须为 0、1 或 4".to_owned());
        }
        if self.ports[index].fault != 0
            || self.active.contains_key(&port)
            || self.pending.contains_key(&port)
            || self.pending_start.contains_key(&port)
        {
            return Err("端口忙碌、故障或仍有未确认报告".to_owned());
        }
        let config = settings.parameters.table();
        let quantity = match (input.quantity, input.consumer) {
            (0, 1) => config.local_card_time,
            (0, _) => config.local_coin_time,
            (quantity, _) => quantity,
        };
        if quantity == 0 {
            return Err("本地启动额度必须大于零".to_owned());
        }
        let mode = u8::from(matches!(config.run_mode, 3 | 4));
        let quota = if mode == 1 {
            Quota::EnergyMwh(u32::from(quantity) * 10_000)
        } else {
            Quota::Duration(Duration::from_secs(u64::from(quantity) * 60))
        };
        let active = self.new_charge(
            Authorization {
                port,
                number: [0; 8],
                mode,
                consumer: input.consumer,
                card: input.card,
            },
            quota,
            index,
            now,
            at,
        );
        let report = active.port_report(
            self.effective_power(port),
            now,
            (config.card_amount_cents / 10) as u8,
        );
        let frame = local_start_report(&report).map_err(|error| error.to_string())?;
        self.active.insert(port, active);
        self.pending_start.insert(
            port,
            PendingReport {
                frame,
                sent_at: None,
            },
        );
        Ok(())
    }

    /// 用相同的计量初值和检测条件创建远程或本地订单。
    fn new_charge(
        &self,
        authorization: Authorization,
        quota: Quota,
        index: usize,
        now: Instant,
        at: OffsetDateTime,
    ) -> ActiveCharge {
        let physical = self.ports[index];
        let power = physical.effective_power();
        let mut detection = Detection::default();
        detection.update(Duration::ZERO, power, physical.connected, &self.rules);
        ActiveCharge {
            authorization,
            quota,
            started_at: at,
            anchor: now,
            elapsed_at_anchor: Duration::ZERO,
            measured_until: Duration::ZERO,
            energy: 0,
            peak: power,
            band: 1,
            detection,
        }
    }

    /// 回复 B9，活动端口先登记稳定 BB，空闲端口只回复 BA。返回是否结束一次充电。
    pub(super) fn stop(
        &mut self,
        frame: &Frame,
        now: Instant,
    ) -> Result<(Frame, bool), FrameError> {
        let port = stop_command(frame)?;
        let Some(index) = self.port_index(port) else {
            return Ok((stop_reply(frame.session, 0, port), false));
        };
        let faulty = self.ports[index].fault != 0;
        let Some(active) = self.active.get(&port) else {
            return Ok((
                stop_reply(frame.session, if faulty { 4 } else { 1 }, port),
                false,
            ));
        };
        self.finish(port, active.elapsed(now), 7)?;
        Ok((
            stop_reply(frame.session, if faulty { 4 } else { 0x10 }, port),
            true,
        ))
    }

    /// 冻结最早到期的设备停机条件；同一时刻优先使用设备检测原因。
    pub(super) fn complete_due(&mut self, now: Instant) -> Result<bool, FrameError> {
        let due: Vec<_> = self
            .active
            .iter()
            .filter_map(|(&port, active)| {
                let detected = if active.authorization.mode < 10 {
                    active.detection.deadline(&self.rules)
                } else {
                    None
                };
                let quota = if self.scenario == Scenario::StopOnCommand {
                    None
                } else {
                    active
                        .limit_elapsed(self.effective_power(port))
                        .map(|limit| {
                            (
                                limit,
                                if active.authorization.by_energy() {
                                    10
                                } else {
                                    0
                                },
                            )
                        })
                };
                let (limit, reason) = detected
                    .into_iter()
                    .chain(quota)
                    .min_by_key(|&(elapsed, _)| elapsed)?;
                (active.elapsed(now) >= limit).then_some((port, limit, reason))
            })
            .collect();
        for &(port, limit, reason) in &due {
            self.finish(port, limit, reason)?;
        }
        Ok(!due.is_empty())
    }

    /// 结清旧规则下已到期的订单，再切换设置。变化的检测规则从当前读数重新计时。
    pub(super) fn configure(
        &mut self,
        settings: &Settings,
        now: Instant,
    ) -> Result<bool, FrameError> {
        let finished = self.complete_due(now)?;
        let rules = ChargingRules::from(settings);
        for (&port, active) in &mut self.active {
            if self.rules.removal != rules.removal {
                active.detection.removed_since = None;
            }
            if self.rules.full != rules.full {
                active.detection.floating_since = None;
            }
            let physical = self.ports[usize::from(port - 1)];
            active.detection.update(
                active.elapsed(now),
                physical.effective_power(),
                physical.connected,
                &rules,
            );
        }
        self.rules = rules;
        Ok(finished)
    }

    /// 推进活动订单的升档，并生成本次连接上报的 C2。
    pub(super) fn update_bands(&mut self, now: Instant) -> Result<Vec<Frame>, FrameError> {
        let mut reports = Vec::new();
        for (&port, active) in &mut self.active {
            let power = self.ports[usize::from(port - 1)].effective_power();
            if let Some(report) = active.update_band(power, active.elapsed(now), &self.rules)? {
                reports.push(report);
            }
        }
        Ok(reports)
    }

    /// 结束达到故障延迟的订单，返回需上报 C0 的端口。
    pub(super) fn inject_faults(
        &mut self,
        now: Instant,
        after: Duration,
    ) -> Result<Vec<u8>, FrameError> {
        let ports: Vec<_> = self
            .active
            .iter()
            .filter_map(|(&port, active)| (active.elapsed(now) >= after).then_some(port))
            .collect();
        for &port in &ports {
            self.finish(port, after, 3)?;
        }
        Ok(ports)
    }

    /// 复位前结束所有活动订单，BB 按故障原因为各端口保留。
    pub(super) fn restart(&mut self, now: Instant) -> Result<(), FrameError> {
        let ports: Vec<_> = self.active.keys().copied().collect();
        for port in ports {
            let elapsed = self.active[&port].elapsed(now);
            self.finish(port, elapsed, 3)?;
        }
        Ok(())
    }

    /// 冻结一个结束帧后才移除活动记录。编码失败时仍保留原充电以便诊断。
    fn finish(&mut self, port: u8, elapsed: Duration, reason: u8) -> Result<(), FrameError> {
        let active = &self.active[&port];
        let meter = active.meter(self.effective_power(port), elapsed);
        let authorization = &active.authorization;
        let frame = charge_end(&ChargeEndReport {
            ended_at: active.started_at + time::Duration::seconds(i64::from(meter.charged_seconds)),
            meter,
            order: authorization.number,
            started_at: active.started_at,
            mode: authorization.mode,
            consumer: authorization.consumer,
            card: authorization.card,
            reason,
            amount_cents: if matches!(authorization.consumer, 0 | 1) {
                self.rules.amount_cents
            } else {
                0
            },
            band: active.band,
        })?;
        if authorization.is_remote() {
            self.completed.insert((port, authorization.number));
        }
        self.active.remove(&port);
        self.pending.insert(
            port,
            PendingReport {
                frame,
                sent_at: None,
            },
        );
        Ok(())
    }

    /// 接受本次连接已发送的 B4 的 B5 确认。
    pub(super) fn acknowledge_local(&mut self, frame: &Frame) -> bool {
        if let Some(port) = local_start_ack(frame)
            && self
                .pending_start
                .get(&port)
                .is_some_and(|report| report.sent_at.is_some())
        {
            self.pending_start.remove(&port);
            return true;
        }
        false
    }

    /// 仅对当前连接已发送的 BB 接受匹配端口的成功 BC，其他端口和拒绝应答保留待处理状态。
    pub(super) fn acknowledge(&mut self, frame: &Frame) -> bool {
        if let Some(port) = charge_end_ack(frame)
            && self
                .pending
                .get(&port)
                .is_some_and(|end| end.sent_at.is_some())
        {
            self.pending.remove(&port);
            return true;
        }
        false
    }

    /// 返回按端口号排列的状态与计量。故障码优先，活动订单仍保留计量块。
    pub(super) fn telemetry(&self, now: Instant) -> (Vec<u8>, Vec<PortMeter>) {
        let mut states: Vec<_> = self.ports.iter().map(|port| port.fault).collect();
        let mut meters = Vec::with_capacity(self.active.len());
        for (&port, active) in &self.active {
            let state = &mut states[usize::from(port - 1)];
            if *state == 0 {
                *state = 1;
            }
            meters.push(active.meter(self.effective_power(port), active.elapsed(now)));
        }
        (states, meters)
    }

    /// 回应指定端口查询，空闲端口与不存在的端口返回对应状态。
    pub(super) fn port_report(
        &self,
        session: [u8; 6],
        port: u8,
        now: Instant,
        debit_tenths: u8,
    ) -> Result<Frame, FrameError> {
        let Some(index) = self.port_index(port) else {
            return single_port_reply(session, port, 0xff, None);
        };
        let active = self.active.get(&port);
        let fault = self.ports[index].fault;
        let status = if fault != 0 {
            fault
        } else {
            u8::from(active.is_some())
        };
        let report =
            active.map(|charge| charge.port_report(self.effective_power(port), now, debit_tenths));
        single_port_reply(session, port, status, report.as_ref())
    }

    /// 判断是否仍有端口充电，供会话选择 15 秒或 60 秒心跳。
    pub(super) fn is_charging(&self) -> bool {
        !self.active.is_empty()
    }

    /// 在同一单调时刻冻结旧功率区间，再更新端口配置或插接状态。
    /// 先结清已经满足额度的充电，避免调功率延迟自然结束的订单。
    pub(super) fn update_port(
        &mut self,
        port: u8,
        now: Instant,
        update: impl FnOnce(&mut PortView),
    ) -> Result<bool, String> {
        let index = self
            .port_index(port)
            .ok_or_else(|| "端口号越界".to_owned())?;
        let finished = self.complete_due(now).map_err(|err| err.to_string())?;
        let previous = self.effective_power(port);
        update(&mut self.ports[index]);
        let current = self.effective_power(port);
        if let Some(active) = self.active.get_mut(&port) {
            let elapsed = active.elapsed(now);
            if previous != current {
                active.energy = active.energy_at(previous, elapsed);
                active.measured_until = elapsed;
                active.peak = active.peak.max(current);
            }
            active
                .detection
                .update(elapsed, current, self.ports[index].connected, &self.rules);
        }
        Ok(finished)
    }

    /// 返回控制端状态，活动订单按当下有效功率纳入尚未冻结的计量区间。
    pub(super) fn snapshot(
        &self,
        online: bool,
        period: Duration,
        now: Instant,
        sensors: Sensors,
        cards: &Cards,
        settings: &Settings,
    ) -> Snapshot {
        Snapshot {
            online,
            sensors,
            cards: cards.statuses.clone(),
            config: settings.parameters.table(),
            remove_power_deciwatts: settings.remove_power_deciwatts,
            ports: self
                .ports
                .iter()
                .copied()
                .enumerate()
                .map(|(index, state)| ((index + 1) as u8, state))
                .collect(),
            charging: self
                .active
                .iter()
                .map(|(&port, active)| ChargeView {
                    port,
                    order: active.authorization.number,
                    mode: active.authorization.mode,
                    energy: (active.energy_at(self.effective_power(port), active.elapsed(now))
                        / NANOS_PER_SECOND)
                        .min(u128::from(u64::MAX)) as u64,
                })
                .collect(),
            heartbeat_seconds: period.as_secs() as u16,
            terminal: Default::default(),
        }
    }

    /// 将 1 开始的合法设备端口号转换为状态数组下标。
    fn port_index(&self, port: u8) -> Option<usize> {
        usize::from(port)
            .checked_sub(1)
            .filter(|&index| index < self.ports.len())
    }

    /// 取得合法端口的贴卡槽，操作贴卡不改变功率区间或订单。
    pub(super) fn present_card_mut(&mut self, port: u8) -> Result<&mut u32, String> {
        let index = self
            .port_index(port)
            .ok_or_else(|| "端口号越界".to_owned())?;
        Ok(&mut self.ports[index].present_card)
    }

    /// 返回合法端口的有效输出。拔出或故障时使用零，配置值保持原样。
    fn effective_power(&self, port: u8) -> u16 {
        self.ports[usize::from(port - 1)].effective_power()
    }
}

impl From<&StartCommand> for Authorization {
    fn from(command: &StartCommand) -> Self {
        Self {
            port: command.port,
            number: command.order,
            mode: command.mode,
            consumer: command.consumer,
            card: command.card,
        }
    }
}

impl Authorization {
    /// 校验状态文件中的订单编号及允许的模式和消费信息。
    fn valid(&self) -> bool {
        self.number
            .iter()
            .all(|byte| byte >> 4 <= 9 && byte & 0x0f <= 9)
            && matches!(self.mode, 0 | 1 | 4 | 10..=12)
            && (self.is_remote()
                || (matches!(self.consumer, 0 | 1 | 4)
                    && matches!(self.mode, 0 | 1)
                    && self.number == [0; 8]))
            && (self.consumer != 3 || self.card != 0)
    }

    /// 远程授权保持 B7 的扫码与在线卡约束。
    fn is_remote(&self) -> bool {
        matches!(self.consumer, 2 | 3)
    }

    /// 原始模式 1 和 11 使用 Wh 授权。
    fn by_energy(&self) -> bool {
        matches!(self.mode, 1 | 11)
    }
}

impl ActiveCharge {
    /// 共享 B3 与 B4 的活动订单状态。
    fn port_report(&self, power: u16, now: Instant, debit_tenths: u8) -> PortChargeReport {
        PortChargeReport {
            meter: self.meter(power, self.elapsed(now)),
            order: self.authorization.number,
            started_at: self.started_at,
            mode: self.authorization.mode,
            consumer: self.authorization.consumer,
            band: self.band,
            debit_tenths,
            card: self.authorization.card,
        }
    }
    /// 返回自原始启动累计的订单时长，进程内使用单调时钟。
    fn elapsed(&self, now: Instant) -> Duration {
        self.elapsed_at_anchor
            .saturating_add(now.saturating_duration_since(self.anchor))
    }

    /// 按累计能量和当前功率预测自然结束。待充电量大于零且功率为零时无法预测。
    fn limit_elapsed(&self, power: u16) -> Option<Duration> {
        let target = match self.quota {
            Quota::Duration(limit) => return Some(limit),
            Quota::EnergyMwh(mwh) => u128::from(mwh) * DECIWATT_NANOS_PER_MWH,
        };
        let to_deliver = target.saturating_sub(self.energy);
        let threshold = if to_deliver == 0 {
            self.measured_until
        } else if power == 0 {
            return None;
        } else {
            let nanos = to_deliver.div_ceil(u128::from(power));
            // Go 文件可能含调整后的 u32 mWh 额度，所以分别转换秒数和亚秒部分。
            self.measured_until.saturating_add(Duration::new(
                (nanos / NANOS_PER_SECOND) as u64,
                (nanos % NANOS_PER_SECOND) as u32,
            ))
        };
        Some(Duration::from_secs(
            threshold
                .as_secs()
                .saturating_add(u64::from(threshold.subsec_nanos() != 0)),
        ))
    }

    /// 加上最后一次功率变更之后的积分，返回读数时刻的累计 0.1 W·ns。
    fn energy_at(&self, power: u16, elapsed: Duration) -> u128 {
        self.energy.saturating_add(
            elapsed.saturating_sub(self.measured_until).as_nanos() * u128::from(power),
        )
    }

    /// 生成 A4 和 BB 的共同计量。能量先换算 mWh，再按协议换算整数 Wh。
    fn meter(&self, power: u16, elapsed: Duration) -> PortMeter {
        let charged_mwh = self.energy_at(power, elapsed) / DECIWATT_NANOS_PER_MWH;
        let (remaining_seconds, remaining_mwh) = match self.quota {
            Quota::EnergyMwh(target) => {
                let left = u128::from(target).saturating_sub(charged_mwh);
                let remaining = (left * DECIWATT_NANOS_PER_MWH / NANOS_PER_SECOND)
                    .checked_div(u128::from(power))
                    .unwrap_or(0);
                (remaining as u64, left)
            }
            Quota::Duration(limit) => (limit.saturating_sub(elapsed).as_secs(), 0),
        };
        PortMeter {
            port: self.authorization.port,
            remaining_seconds: remaining_seconds.min(MAX_WIRE_SECONDS) as u32,
            charged_seconds: elapsed.as_secs().min(MAX_WIRE_SECONDS) as u32,
            remaining_wh: (remaining_mwh / 1000).min(u128::from(u16::MAX)) as u16,
            charged_wh: (charged_mwh / 1000).min(u128::from(u16::MAX)) as u16,
            power_deciwatts: power,
        }
    }
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use protocol_dc589::{ConfigTable, Parameters};

    use super::*;

    /// 构造 1 号端口的扫码启动样本，额度由模式决定单位。
    fn command(mode: u8, quantity: u16) -> Frame {
        let mut data = vec![0; 19];
        data[0] = 1;
        data[8] = 1;
        data[9] = mode;
        data[10] = 2;
        data[11..13].copy_from_slice(&quantity.to_le_bytes());
        Frame {
            command: 0xb7,
            session: [1; 6],
            data,
        }
    }

    #[test]
    fn quota_units_and_natural_stop_at_the_first_complete_second() {
        for (scenario, mode, end_seconds, end_duration, charged_wh, reason) in [
            (Scenario::ByTime, 0, 60, [1, 0, 0], 2, 0),
            (Scenario::ByEnergy, 1, 24, [0, 0, 24], 1, 10),
        ] {
            let mut charging = Charging::new(2, 1500, scenario);
            let start = command(mode, 1);
            let at = OffsetDateTime::from_unix_timestamp(1_795_874_400).unwrap();
            let now = Instant::now();
            assert!(charging.start(&start, now, at).1);
            assert!(
                !charging
                    .complete_due(now + Duration::from_secs(end_seconds - 1))
                    .unwrap()
            );
            assert!(
                charging
                    .complete_due(now + Duration::from_secs(end_seconds + 6))
                    .unwrap()
            );
            let end = &charging.pending[&1].frame.data;
            assert_eq!(&end[26..29], &end_duration);
            assert_eq!(&end[32..34], &[charged_wh, 0]);
            assert_eq!(end[40], reason);
        }
    }

    #[test]
    fn integrates_each_power_interval_and_pauses_energy_while_unplugged() {
        let mut charging = Charging::new(2, 1500, Scenario::ByEnergy);
        let at = OffsetDateTime::from_unix_timestamp(1_795_874_400).unwrap();
        let start = Instant::now();
        let after = |seconds| start + Duration::from_secs(seconds);
        assert!(charging.start(&command(1, 2), start, at).1);

        charging
            .update_port(1, after(12), |port| port.power_deciwatts = 3000)
            .unwrap();
        assert_eq!(charging.telemetry(after(13)).1[0].charged_wh, 0);
        charging
            .update_port(1, after(18), |port| port.connected = false)
            .unwrap();
        let (states, meters) = charging.telemetry(after(48));
        assert_eq!(states, [1, 0]);
        assert_eq!(meters[0].power_deciwatts, 0);
        assert_eq!(meters[0].charged_wh, 1);
        assert!(!charging.complete_due(after(48)).unwrap());

        charging
            .update_port(1, after(48), |port| port.connected = true)
            .unwrap();
        assert_eq!(charging.telemetry(after(49)).1[0].power_deciwatts, 3000);
        assert!(!charging.complete_due(after(59)).unwrap());
        assert!(charging.complete_due(after(60)).unwrap());
        let end = &charging.pending[&1].frame.data;
        assert_eq!(&end[26..29], &[1, 0, 0]);
        assert_eq!(&end[32..34], &[2, 0]);
    }

    #[test]
    fn retains_subsecond_energy_when_power_changes() {
        let mut charging = Charging::new(1, 1500, Scenario::StopOnCommand);
        let at = OffsetDateTime::from_unix_timestamp(1_795_874_400).unwrap();
        let start = Instant::now();
        assert!(charging.start(&command(0, 1), start, at).1);
        charging
            .update_port(1, start + Duration::from_millis(500), |port| {
                port.power_deciwatts = 3000
            })
            .unwrap();
        let state = charging.snapshot(
            true,
            Duration::from_secs(15),
            start + Duration::from_secs(1),
            Sensors::default(),
            &Cards::default(),
            &Settings::default(),
        );
        assert_eq!(state.charging[0].energy, 2250);
    }

    #[test]
    fn band_increase_scales_remaining_time_and_energy_only_once() {
        let at = OffsetDateTime::from_unix_timestamp(1_795_874_400).unwrap();
        let now = Instant::now();
        let settings = Settings {
            parameters: Parameters::from_table(ConfigTable {
                tier_ratio_percent: [100, 90, 80, 70, 60],
                ..ConfigTable::default()
            })
            .unwrap(),
            ..Settings::default()
        };
        let after = |seconds| now + Duration::from_secs(seconds);
        let mut time_charge = Charging::new(1, 1500, Scenario::ByTime);
        time_charge.configure(&settings, now).unwrap();
        assert!(time_charge.start(&command(0, 100), now, at).1);
        let reports = time_charge.update_bands(after(60)).unwrap();
        assert_eq!(reports[0].data, [1, 1, 99, 0, 89, 0, 2, 0xdc, 5]);
        time_charge
            .update_port(1, after(60), |port| port.power_deciwatts = 2500)
            .unwrap();
        let reports = time_charge.update_bands(after(60)).unwrap();
        assert_eq!(reports[0].data, [1, 2, 89, 0, 79, 0, 3, 0xc4, 9]);
        time_charge
            .update_port(1, after(61), |port| port.power_deciwatts = 900)
            .unwrap();
        assert!(time_charge.update_bands(after(62)).unwrap().is_empty());
        assert_eq!(time_charge.active[&1].band, 3);

        let mut energy_charge = Charging::new(1, 1500, Scenario::ByEnergy);
        energy_charge.configure(&settings, now).unwrap();
        assert!(energy_charge.start(&command(1, 2), now, at).1);
        assert_eq!(energy_charge.update_bands(after(5)).unwrap().len(), 1);
        assert!(matches!(
            energy_charge.active[&1].quota,
            Quota::EnergyMwh(1820)
        ));
        assert!(energy_charge.update_bands(after(6)).unwrap().is_empty());
    }

    #[test]
    fn removal_window_resets_after_replug_and_skips_long_modes() {
        let at = OffsetDateTime::from_unix_timestamp(1_795_874_400).unwrap();
        let now = Instant::now();
        let after = |seconds| now + Duration::from_secs(seconds);
        let settings = Settings {
            parameters: Parameters::from_table(ConfigTable {
                remove_seconds: 5,
                ..ConfigTable::default()
            })
            .unwrap(),
            remove_power_deciwatts: 100,
        };
        for mode in [0, 4, 10, 11, 12] {
            let mut charging = Charging::new(1, 1500, Scenario::StopOnCommand);
            charging.configure(&settings, now).unwrap();
            assert!(charging.start(&command(mode, 5), now, at).1);
            charging
                .update_port(1, after(1), |port| port.connected = false)
                .unwrap();
            assert!(!charging.complete_due(after(5)).unwrap());
            charging
                .update_port(1, after(5), |port| port.connected = true)
                .unwrap();
            charging
                .update_port(1, after(6), |port| port.power_deciwatts = 100)
                .unwrap();
            assert!(!charging.complete_due(after(10)).unwrap());
            assert_eq!(charging.complete_due(after(11)).unwrap(), mode < 10);
            if mode < 10 {
                assert_eq!(charging.pending[&1].frame.data[40], 1);
            } else {
                assert!(charging.update_bands(after(12)).unwrap().is_empty());
            }
        }
    }

    #[test]
    fn floating_stop_requires_continuous_positive_low_power() {
        let at = OffsetDateTime::from_unix_timestamp(1_795_874_400).unwrap();
        let now = Instant::now();
        let after = |seconds| now + Duration::from_secs(seconds);
        let settings = Settings {
            parameters: Parameters::from_table(ConfigTable {
                stop_when_full: 1,
                float_deci_watts: 50,
                float_seconds: 120,
                ..ConfigTable::default()
            })
            .unwrap(),
            ..Settings::default()
        };
        let mut charging = Charging::new(1, 50, Scenario::StopOnCommand);
        charging.configure(&settings, now).unwrap();
        assert!(charging.start(&command(0, 5), now, at).1);
        charging
            .update_port(1, after(100), |port| port.power_deciwatts = 0)
            .unwrap();
        charging
            .update_port(1, after(101), |port| port.power_deciwatts = 50)
            .unwrap();
        assert!(!charging.complete_due(after(220)).unwrap());
        assert!(charging.complete_due(after(221)).unwrap());
        assert_eq!(charging.pending[&1].frame.data[40], 2);
    }
}
