use std::collections::{BTreeMap, VecDeque};

use protocol_dc589::{DeviceTelemetry, Frame, fault_ack, fault_port};
use serde::{Deserialize, Serialize};
use tokio::time::{Duration, Instant};

/// 整机读数及尚待平台确认的本地故障。
#[derive(Default)]
pub(super) struct Health {
    /// 当前传感器读数。
    pub(super) sensors: Sensors,
    /// 已入队的 C0 报告。
    pub(super) faults: FaultReports,
}

/// 传感器读数和高温保护配置。默认与 Go 模拟器一致。
#[derive(Clone, Copy, Deserialize, Serialize)]
#[serde(default)]
pub(super) struct Sensors {
    /// 输入电压，单位 V。
    pub(super) voltage_v: u16,
    /// 当前摄氏温度，范围 -50 至 205。
    pub(super) temperature_c: i16,
    /// 当前是否触发烟感。
    pub(super) smoke: bool,
    /// 高温保护阈值，范围 50 至 100 °C。0xff 表示关闭。
    pub(super) temperature_guard: u8,
}

impl Default for Sensors {
    fn default() -> Self {
        Self {
            voltage_v: 220,
            temperature_c: 25,
            smoke: false,
            temperature_guard: 80,
        }
    }
}

impl Sensors {
    /// 验证存档或控制输入中的传感器配置。
    pub(super) fn valid(self) -> bool {
        (-50..=205).contains(&self.temperature_c)
            && matches!(self.temperature_guard, 50..=100 | 0xff)
    }

    /// 合成 A4 整机状态。位 0 为高温，位 1 为烟感，两位独立，可同时为 1。
    /// 高温在阈值不是 0xff 且当前温度达到阈值时置位。温度单位为 °C，阈值 0xff 表示关闭保护。
    pub(super) fn telemetry(self) -> DeviceTelemetry {
        let mut status = 0;
        if self.temperature_guard != 0xff && self.temperature_c >= i16::from(self.temperature_guard)
        {
            status |= DeviceTelemetry::HIGH_TEMPERATURE;
        }
        if self.smoke {
            status |= DeviceTelemetry::SMOKE;
        }
        DeviceTelemetry {
            status,
            voltage_v: self.voltage_v,
            temperature_c: self.temperature_c,
        }
    }

    /// 返回高温 C0 的故障码。达到保护阈值时为 0xAA，否则为 0，表示不入队。
    /// 只看高温位。烟感同时置位时整机状态不再等于 1，不能因此漏报 0xAA。
    pub(super) fn temperature_fault_code(self) -> u8 {
        if (self.telemetry().status & DeviceTelemetry::HIGH_TEMPERATURE) != 0 {
            0xaa
        } else {
            0
        }
    }
}

/// C1 只能确认端口，因此每个端口及整机各最多有一条已发送且等待确认的报告。
#[derive(Default)]
pub(super) struct FaultReports {
    /// 每个端口的 C0 按生成顺序投递。
    pub(super) queues: BTreeMap<u8, FaultQueue>,
}

/// 同一报告端口等待投递的序列。
#[derive(Default)]
pub(super) struct FaultQueue {
    /// 包含首条正在等待 C1 的报告。
    pub(super) frames: VecDeque<Frame>,
    /// 首条报告本次连接的发送时间。重连时清除。
    pub(super) sent_at: Option<Instant>,
}

impl FaultReports {
    /// 提交一条已编码的 C0，校验端口后排到对应队尾。
    pub(super) fn push(&mut self, frame: Frame) -> Result<(), protocol_dc589::FrameError> {
        let port = fault_port(&frame)?;
        self.queues.entry(port).or_default().frames.push_back(frame);
        Ok(())
    }

    /// 仅在本次连接确实发送过该端口的 C0 后接受成功确认。
    pub(super) fn acknowledge(&mut self, frame: &Frame) -> bool {
        let Some(port) = fault_ack(frame) else {
            return false;
        };
        let Some(queue) = self.queues.get_mut(&port) else {
            return false;
        };
        if queue.sent_at.take().is_none() {
            return false;
        }
        queue.frames.pop_front();
        if queue.frames.is_empty() {
            self.queues.remove(&port);
        }
        true
    }

    /// 有确认超时时由设备循环重连，重新投递原始报告。
    pub(super) fn timed_out(&self, now: Instant, limit: Duration) -> bool {
        self.queues.values().any(|queue| {
            queue
                .sent_at
                .is_some_and(|sent| now.duration_since(sent) >= limit)
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sensors(temperature_c: i16, smoke: bool, temperature_guard: u8) -> Sensors {
        Sensors {
            temperature_c,
            smoke,
            temperature_guard,
            ..Sensors::default()
        }
    }

    #[test]
    fn smoke_and_high_temperature_share_the_status_byte() {
        let both = sensors(80, true, 80);
        assert_eq!(
            both.telemetry().status,
            DeviceTelemetry::HIGH_TEMPERATURE | DeviceTelemetry::SMOKE
        );
        assert_eq!(both.temperature_fault_code(), 0xaa);

        let hot = sensors(80, false, 80);
        assert_eq!(hot.telemetry().status, DeviceTelemetry::HIGH_TEMPERATURE);
        assert_eq!(hot.temperature_fault_code(), 0xaa);

        let smoke_only = sensors(79, true, 80);
        assert_eq!(smoke_only.telemetry().status, DeviceTelemetry::SMOKE);
        assert_eq!(smoke_only.temperature_fault_code(), 0);

        // 0xff 关闭高温保护，高温读数不再占位，烟感位仍保留。
        let guard_off = sensors(200, true, 0xff);
        assert_eq!(guard_off.telemetry().status, DeviceTelemetry::SMOKE);
        assert_eq!(guard_off.temperature_fault_code(), 0);

        let clear = sensors(25, false, 80);
        assert_eq!(clear.telemetry().status, 0);
        assert_eq!(clear.temperature_fault_code(), 0);
    }
}
