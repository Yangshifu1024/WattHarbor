use time::OffsetDateTime;

use crate::{Frame, FrameError, connection::encode_time};

/// 平台远程启动指令 B7。
pub const START_CHARGE: u8 = 0xb7;
/// 平台远程停止指令 B9。
pub const STOP_CHARGE: u8 = 0xb9;
/// 平台收到充电结束上报后的确认指令 BC。
pub const CHARGE_END_ACK: u8 = 0xbc;

/// B7 的授权内容，命令会话号保存在帧头。
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct StartCommand {
    /// 端口编号，从 1 开始。
    pub port: u8,
    /// 八字节 BCD 订单号，结束上报时原样回显。
    pub order: [u8; 8],
    /// 设备充电类型原码，决定授权数量的单位。
    pub mode: u8,
    /// 消费类型，2 为扫码，3 为在线卡。
    pub consumer: u8,
    /// 授权数量，时长模式单位为分钟，电量模式单位为 Wh。
    pub quantity: u16,
    /// 在线卡号，非在线卡模式为零。
    pub card: u32,
    /// 在线卡余额，单位 0.1 元。
    pub card_balance: u16,
}

/// 单个充电端口的读数，单位与 A4 和 BB 的线缆字段一致。
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct PortMeter {
    /// 端口编号，从 1 开始。
    pub port: u8,
    /// 预计剩余时间，单位秒。
    pub remaining_seconds: u32,
    /// 已充电时长，单位秒。
    pub charged_seconds: u32,
    /// 剩余授权电量，单位 Wh。无电量授权的模式填写零。
    pub remaining_wh: u16,
    /// 累计充入电量，单位 Wh。
    pub charged_wh: u16,
    /// 采样瞬时功率，单位 0.1 W。
    pub power_deciwatts: u16,
}

/// BB 的最终测量结果与订单信息。
pub struct ChargeEndReport {
    /// 最终时长、电量、功率及端口。
    pub meter: PortMeter,
    /// B7 授权的原始订单号。
    pub order: [u8; 8],
    /// 开始充电时刻，在线路上按北京时间精确到秒。
    pub started_at: OffsetDateTime,
    /// 结束充电时刻，线上时区和精度与开始时间相同。
    pub ended_at: OffsetDateTime,
    /// B7 的充电类型原码。
    pub mode: u8,
    /// B7 的消费类型原码。
    pub consumer: u8,
    /// B7 的卡号，非在线卡模式填零。
    pub card: u32,
    /// 结束原因，0 为时间耗尽，7 为远程停止，10 为电量耗尽。
    pub reason: u8,
    /// 投币或离线卡的本地金额，单位分。
    pub amount_cents: u16,
    /// 设备充电档位。1 至 5 为第一至第五档，6 至 8 为双口八档插座的扩展档。
    pub band: u8,
}

/// 解码 B7 的 19 字节载荷。零端口和非十进制订单号返回载荷错误。
pub fn start_command(frame: &Frame) -> Result<StartCommand, FrameError> {
    let data = &frame.data;
    if frame.command != START_CHARGE || data.len() != 19 || data[0] == 0 {
        return Err(FrameError::Payload("B7 启动命令"));
    }
    let mut order = [0; 8];
    order.copy_from_slice(&data[1..9]);
    if !is_bcd_order(order) {
        return Err(FrameError::Payload("B7 订单号 BCD"));
    }
    Ok(StartCommand {
        port: data[0],
        order,
        mode: data[9],
        consumer: data[10],
        quantity: u16::from_le_bytes([data[11], data[12]]),
        card: u32::from_le_bytes([data[13], data[14], data[15], data[16]]),
        card_balance: u16::from_le_bytes([data[17], data[18]]),
    })
}

/// 构造 B8，回显 B7 的会话号及端口，结果码零表示启动成功。
pub fn start_reply(session: [u8; 6], result: u8, port: u8) -> Frame {
    Frame {
        command: 0xb8,
        session,
        data: vec![result, port],
    }
}

/// 解码 B9 中唯一的非零端口号。
pub fn stop_command(frame: &Frame) -> Result<u8, FrameError> {
    match frame.data.as_slice() {
        [port] if frame.command == STOP_CHARGE && *port != 0 => Ok(*port),
        _ => Err(FrameError::Payload("B9 停止命令")),
    }
}

/// 构造 BA，回显 B9 的会话号及端口，结果码 `0x10` 表示停止成功。
pub fn stop_reply(session: [u8; 6], result: u8, port: u8) -> Frame {
    Frame {
        command: 0xba,
        session,
        data: vec![result, port],
    }
}

/// 编码固定 44 字节的 BB。设备主动上报使用零会话号，扫码或在线卡的金额字段填零。
/// 档位须为 1 至 8，其中 6 至 8 供双口八档插座使用。
/// 端口为 0、结束时间早于开始时间、订单号不是 BCD 或档位超出范围时返回 `Payload`。
pub fn charge_end(report: &ChargeEndReport) -> Result<Frame, FrameError> {
    let meter = &report.meter;
    if meter.port == 0
        || !(1..=8).contains(&report.band)
        || report.ended_at < report.started_at
        || !is_bcd_order(report.order)
    {
        return Err(FrameError::Payload("BB 结束上报"));
    }
    let mut data = vec![0; 44];
    data[0] = 1;
    data[1] = meter.port;
    data[2..10].copy_from_slice(&report.order);
    data[10..16].copy_from_slice(&encode_time(report.started_at)?);
    data[16..22].copy_from_slice(&encode_time(report.ended_at)?);
    data[22..25].copy_from_slice(&encode_duration(meter.remaining_seconds)?);
    data[25] = report.mode;
    data[26..29].copy_from_slice(&encode_duration(meter.charged_seconds)?);
    data[29] = report.consumer;
    data[30..32].copy_from_slice(&meter.remaining_wh.to_le_bytes());
    data[32..34].copy_from_slice(&meter.charged_wh.to_le_bytes());
    data[34..36].copy_from_slice(&report.amount_cents.to_le_bytes());
    data[36..40].copy_from_slice(&report.card.to_le_bytes());
    data[40] = report.reason;
    data[41] = report.band;
    data[42..44].copy_from_slice(&meter.power_deciwatts.to_le_bytes());
    Ok(Frame {
        command: 0xbb,
        session: [0; 6],
        data,
    })
}

/// 充电升档时的 C2 计量。
pub struct ChargingBandReport {
    /// 从 1 开始的端口号。
    pub port: u8,
    /// 调整前的档位，范围 1 至 5。
    pub band_before: u8,
    /// 调整后的档位，范围 1 至 5。
    pub band_after: u8,
    /// 调整前剩余整分钟。
    pub minutes_before: u16,
    /// 调整后剩余整分钟。
    pub minutes_after: u16,
    /// 这次上报的有效功率，单位 0.1 W。
    pub power_deciwatts: u16,
}

/// 构造零会话 C2。字段顺序沿用 Go Gateway 使用的布局。
pub fn charging_band(report: &ChargingBandReport) -> Result<Frame, FrameError> {
    if report.port == 0
        || !(1..=5).contains(&report.band_before)
        || !(1..=5).contains(&report.band_after)
    {
        return Err(FrameError::Payload("C2 端口或档位"));
    }
    let mut data = vec![report.port, report.band_before];
    data.extend_from_slice(&report.minutes_before.to_le_bytes());
    data.extend_from_slice(&report.minutes_after.to_le_bytes());
    data.push(report.band_after);
    data.extend_from_slice(&report.power_deciwatts.to_le_bytes());
    Ok(Frame {
        command: 0xc2,
        session: [0; 6],
        data,
    })
}

/// 读取对零会话 BB 的成功确认端口。无效、拒绝或不匹配的应答返回空。
pub fn charge_end_ack(frame: &Frame) -> Option<u8> {
    match frame.data.as_slice() {
        [0, port] if frame.command == CHARGE_END_ACK && frame.session == [0; 6] && *port != 0 => {
            Some(*port)
        }
        _ => None,
    }
}

/// 检查订单号的每个半字节是否为十进制数字。
pub(crate) fn is_bcd_order(order: [u8; 8]) -> bool {
    order.iter().all(|byte| byte >> 4 <= 9 && byte & 0x0f <= 9)
}

/// 将秒数拆成两字节小端分钟和一字节秒余数。超过线缆范围时返回错误。
pub(crate) fn encode_duration(seconds: u32) -> Result<[u8; 3], FrameError> {
    let minutes = u16::try_from(seconds / 60).map_err(|_| FrameError::Payload("端口计量时长"))?;
    let [low, high] = minutes.to_le_bytes();
    Ok([low, high, (seconds % 60) as u8])
}
