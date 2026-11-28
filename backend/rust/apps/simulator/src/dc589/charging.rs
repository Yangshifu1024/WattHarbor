use std::collections::{BTreeMap, HashSet};

use clap::ValueEnum;
use protocol_dc589::{
    ChargeEndReport, Frame, FrameError, PortMeter, StartCommand, charge_end, charge_end_ack,
    start_command, start_reply, stop_command, stop_reply,
};
use serde::{Deserialize, Serialize};
use time::OffsetDateTime;
use tokio::time::{Duration, Instant};

use super::cards::Cards;
use super::control::{ChargeView, PortView, Snapshot};
use super::health::Sensors;
use super::settings::Settings;
pub(super) mod state;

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
    /// 到达授权额度后仍等待平台发来 B9。
    StopOnCommand,
    /// 用 B8 明确拒绝启动。
    RejectStart,
}

/// 模拟板上的活动充电、已完成订单和待确认结束帧。该状态在 TCP 重连间保留。
pub(super) struct Charging {
    /// 每个端口的插接与配置功率，下标等于端口编号减一。
    ports: Vec<PortView>,
    /// 设备行为场景。
    scenario: Scenario,
    /// 以端口号索引的充电记录。
    active: BTreeMap<u8, ActiveCharge>,
    /// 同一端口已结束的原始设备订单号用于拒绝迟到 START。
    completed: HashSet<(u8, [u8; 8])>,
    /// BC 只包含端口号，所以每个端口至多有一条尚未确认的 BB。
    pub(super) pending: BTreeMap<u8, PendingEnd>,
}

/// 一条等待 BC 的稳定 BB 及当前连接的投递状态。
pub(super) struct PendingEnd {
    /// 重连时重发相同的 BB 字节。
    pub(super) frame: Frame,
    /// 该 BB 在当前连接发送的时刻。未发送或即将重连时为空。
    pub(super) sent_at: Option<Instant>,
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
            active: BTreeMap::new(),
            completed: HashSet::new(),
            pending: BTreeMap::new(),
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
            self.active.insert(
                port,
                ActiveCharge {
                    authorization,
                    quota,
                    started_at: at,
                    anchor: now,
                    elapsed_at_anchor: Duration::ZERO,
                    measured_until: Duration::ZERO,
                    energy: 0,
                    peak: self.effective_power(port),
                },
            );
            return (start_reply(frame.session, 0, port), true);
        };
        (start_reply(frame.session, result, port), false)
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

    /// 按原授权推进自然结束。断线跨过截止点时仍以授权耗尽的秒数和计量生成 BB。
    pub(super) fn complete_due(&mut self, now: Instant) -> Result<bool, FrameError> {
        if self.scenario == Scenario::StopOnCommand {
            return Ok(false);
        }
        let due: Vec<_> = self
            .active
            .iter()
            .filter_map(|(&port, active)| {
                let limit = active.limit_elapsed(self.effective_power(port))?;
                (active.elapsed(now) >= limit).then_some((
                    port,
                    limit,
                    if active.authorization.by_energy() {
                        10
                    } else {
                        0
                    },
                ))
            })
            .collect();
        for &(port, limit, reason) in &due {
            self.finish(port, limit, reason)?;
        }
        Ok(!due.is_empty())
    }

    /// 冻结一个结束帧后才移除活动记录。编码失败时仍保留原充电以便诊断。
    fn finish(&mut self, port: u8, elapsed: Duration, reason: u8) -> Result<(), FrameError> {
        let active = &self.active[&port];
        let meter = active.meter(self.effective_power(port), elapsed);
        let band = if matches!(active.authorization.mode, 0 | 1) && meter.charged_seconds > 0 {
            active.peak.div_ceil(1000).clamp(1, 5) as u8
        } else {
            1
        };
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
            band,
        })?;
        self.completed.insert((port, authorization.number));
        self.active.remove(&port);
        self.pending.insert(
            port,
            PendingEnd {
                frame,
                sent_at: None,
            },
        );
        Ok(())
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
        if let Some(active) = self.active.get_mut(&port)
            && previous != current
        {
            let elapsed = active.elapsed(now);
            active.energy = active.energy_at(previous, elapsed);
            active.measured_until = elapsed;
            active.peak = active.peak.max(current);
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
        let state = self.ports[usize::from(port - 1)];
        if state.connected && state.fault == 0 {
            state.power_deciwatts
        } else {
            0
        }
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
            && matches!(self.consumer, 2 | 3)
            && (self.consumer != 3 || self.card != 0)
    }

    /// 原始模式 1 和 11 使用 Wh 授权。
    fn by_energy(&self) -> bool {
        matches!(self.mode, 1 | 11)
    }
}

impl ActiveCharge {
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
}
