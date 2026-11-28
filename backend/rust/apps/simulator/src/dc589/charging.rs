use std::collections::{BTreeMap, HashSet};

use clap::ValueEnum;
use protocol_dc589::{
    ChargeEndReport, Frame, FrameError, PortMeter, StartCommand, charge_end, charge_end_ack,
    start_command, start_reply, stop_command, stop_reply,
};
use time::{Duration, OffsetDateTime};
use tokio::time::Instant;

/// 1 mWh 等于 36 个 0.1 W·s 累加单位。
const DECIWATT_SECONDS_PER_MWH: u64 = 36;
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
    /// 可用端口数，从 1 到该值均有效。
    ports: u8,
    /// 固定输出功率，单位 0.1 W，取值大于零。
    power: u16,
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
    /// 启动命令保存额定额度、计量模式和订单号。
    command: StartCommand,
    /// 校时后的启动时间，编码 BB 时使用。
    started_at: OffsetDateTime,
    /// 计量的单调时钟起点，后续校时和重连不改变计量起点。
    started: Instant,
}

impl Charging {
    /// 建立给定端口数、输出功率和场景的空闲充电状态。
    pub(super) fn new(ports: u8, power: u16, scenario: Scenario) -> Self {
        Self {
            ports,
            power,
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
        // BC 无法区分同一端口的两笔订单，确认旧 BB 之前只能拒绝新的 B7。
        let result = if port > self.ports {
            3
        } else if self.scenario == Scenario::RejectStart {
            1
        } else if !matches!(command.mode, 0 | 1 | 4 | 10..=12)
            || command.quantity == 0
            || !matches!(command.consumer, 2 | 3)
            || (command.consumer == 3 && command.card == 0)
            || self.pending.contains_key(&port)
            || self.completed.contains(&(port, command.order))
        {
            2
        } else if let Some(active) = self.active.get(&port) {
            let previous = &active.command;
            // Go 实现按原订单号、模式、卡和消费类型识别重发，保留第一次授权数量。
            u8::from(
                previous.order != command.order
                    || previous.mode != command.mode
                    || previous.card != command.card
                    || previous.consumer != command.consumer,
            ) * 2
        } else {
            self.active.insert(
                port,
                ActiveCharge {
                    command,
                    started_at: at,
                    started: now,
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
        let Some(active) = self.active.get(&port) else {
            return Ok((
                stop_reply(frame.session, u8::from(port <= self.ports), port),
                false,
            ));
        };
        let elapsed = active.elapsed(now);
        self.finish(port, elapsed, 7)?;
        Ok((stop_reply(frame.session, 0x10, port), true))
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
                let limit = active.limit_seconds(self.power);
                (active.elapsed(now) >= limit).then_some((
                    port,
                    limit,
                    if active.by_energy() { 10 } else { 0 },
                ))
            })
            .collect();
        for &(port, limit, reason) in &due {
            self.finish(port, limit, reason)?;
        }
        Ok(!due.is_empty())
    }

    /// 冻结一个结束帧后才移除活动记录。编码失败时仍保留原充电以便诊断。
    fn finish(&mut self, port: u8, elapsed: u64, reason: u8) -> Result<(), FrameError> {
        let active = &self.active[&port];
        let meter = active.meter(self.power, elapsed);
        let command = &active.command;
        let frame = charge_end(&ChargeEndReport {
            ended_at: active.started_at + Duration::seconds(i64::from(meter.charged_seconds)),
            meter,
            order: command.order,
            started_at: active.started_at,
            mode: command.mode,
            consumer: command.consumer,
            card: command.card,
            reason,
            band: if matches!(command.mode, 0 | 1) && elapsed > 0 {
                self.power.div_ceil(1000).clamp(1, 5) as u8
            } else {
                1
            },
        })?;
        self.completed.insert((port, command.order));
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
    pub(super) fn acknowledge(&mut self, frame: &Frame) {
        if let Some(port) = charge_end_ack(frame)
            && self
                .pending
                .get(&port)
                .is_some_and(|end| end.sent_at.is_some())
        {
            self.pending.remove(&port);
        }
    }

    /// 返回按端口号排列的状态与计量。空闲端口的状态为零，充电端口为一。
    pub(super) fn telemetry(&self, now: Instant) -> (Vec<u8>, Vec<PortMeter>) {
        let mut states = vec![0; usize::from(self.ports)];
        let mut meters = Vec::with_capacity(self.active.len());
        for (&port, active) in &self.active {
            states[usize::from(port - 1)] = 1;
            meters.push(active.meter(self.power, active.elapsed(now)));
        }
        (states, meters)
    }

    /// 判断是否仍有端口充电，供会话选择 15 秒或 60 秒心跳。
    pub(super) fn is_charging(&self) -> bool {
        !self.active.is_empty()
    }
}

impl ActiveCharge {
    /// 原始模式 1 和 11 使用 Wh 授权。
    fn by_energy(&self) -> bool {
        matches!(self.command.mode, 1 | 11)
    }

    /// 返回当前充电的整秒数，早于启动的样本按零秒处理。
    fn elapsed(&self, now: Instant) -> u64 {
        now.saturating_duration_since(self.started).as_secs()
    }

    /// 返回自然结束的整秒阈值。电量模式向上取整到第一个达到授权额度的计量秒。
    fn limit_seconds(&self, power: u16) -> u64 {
        let quantity = u64::from(self.command.quantity);
        if self.by_energy() {
            (quantity * 1000 * DECIWATT_SECONDS_PER_MWH).div_ceil(u64::from(power))
        } else {
            quantity * 60
        }
    }

    /// 从固定功率积分得到 A4 与 BB 的共同计量。中间值先保留 mWh，再按协议换算整数 Wh。
    fn meter(&self, power: u16, elapsed: u64) -> PortMeter {
        let charged_mwh = elapsed.saturating_mul(u64::from(power)) / DECIWATT_SECONDS_PER_MWH;
        let (remaining_seconds, remaining_mwh) = if self.by_energy() {
            let left = (u64::from(self.command.quantity) * 1000).saturating_sub(charged_mwh);
            (left * DECIWATT_SECONDS_PER_MWH / u64::from(power), left)
        } else {
            (self.limit_seconds(power).saturating_sub(elapsed), 0)
        };
        PortMeter {
            port: self.command.port,
            remaining_seconds: remaining_seconds.min(MAX_WIRE_SECONDS) as u32,
            charged_seconds: elapsed.min(MAX_WIRE_SECONDS) as u32,
            remaining_wh: (remaining_mwh / 1000) as u16,
            charged_wh: (charged_mwh / 1000).min(u64::from(u16::MAX)) as u16,
            power_deciwatts: power,
        }
    }
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use super::*;

    #[test]
    fn quota_units_and_natural_stop_at_the_first_complete_second() {
        for (scenario, mode, end_seconds, end_duration, charged_wh, reason) in [
            (Scenario::ByTime, 0, 60, [1, 0, 0], 2, 0),
            (Scenario::ByEnergy, 1, 24, [0, 0, 24], 1, 10),
        ] {
            let mut charging = Charging::new(2, 1500, scenario);
            let mut data = vec![0; 19];
            data[0] = 1;
            data[8] = 1;
            data[9] = mode;
            data[10] = 2;
            data[11] = 1;
            let start = Frame {
                command: 0xb7,
                session: [1; 6],
                data,
            };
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
}
