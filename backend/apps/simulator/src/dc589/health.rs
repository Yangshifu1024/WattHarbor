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

    /// 获取 A4 使用的整机读数，烟感优先，其次检查高温阈值。
    pub(super) fn telemetry(self) -> DeviceTelemetry {
        let status = if self.smoke {
            2
        } else {
            u8::from(
                self.temperature_guard != 0xff
                    && self.temperature_c >= i16::from(self.temperature_guard),
            )
        };
        DeviceTelemetry {
            status,
            voltage_v: self.voltage_v,
            temperature_c: self.temperature_c,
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
