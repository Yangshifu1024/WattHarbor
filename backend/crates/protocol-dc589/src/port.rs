use time::OffsetDateTime;

use crate::{Frame, FrameError, PortMeter, charge::encode_duration, connection::encode_time};

/// 平台请求单路状态的 B2。
pub const SINGLE_PORT_QUERY: u8 = 0xb2;
/// 设备主动上报本地启动的 B4。
pub const LOCAL_START: u8 = 0xb4;
/// 平台确认本地启动的 B5。
pub const LOCAL_START_ACK: u8 = 0xb5;

/// 编码 Go 兼容的 B4。本地启动与 B3 使用相同的端口数据布局。
pub fn local_start_report(charge: &PortChargeReport) -> Result<Frame, FrameError> {
    let mut frame = single_port_reply([0; 6], charge.meter.port, 1, Some(charge))?;
    frame.command = LOCAL_START;
    Ok(frame)
}

/// 校验状态文件中保存的本地启动报告，返回其端口。
pub fn local_start_port(frame: &Frame) -> Result<u8, FrameError> {
    if frame.command == LOCAL_START
        && frame.session == [0; 6]
        && frame.data.len() == 36
        && frame.data[0] != 0
        && frame.data[1] == 1
        && matches!(frame.data[23], 0 | 1 | 4)
    {
        return Ok(frame.data[0]);
    }
    Err(FrameError::Payload("B4 本地启动"))
}

/// 只有匹配 B4 零会话且结果成功的 B5 才确认该端口。
pub fn local_start_ack(frame: &Frame) -> Option<u8> {
    match frame.data.as_slice() {
        [0, port] if frame.command == LOCAL_START_ACK && frame.session == [0; 6] && *port != 0 => {
            Some(*port)
        }
        _ => None,
    }
}

/// B3 活动端口的完整订单读数。
pub struct PortChargeReport {
    /// 当前端口的时间、电量和功率遥测。
    pub meter: PortMeter,
    /// 八字节 BCD 订单号。
    pub order: [u8; 8],
    /// 启动时间，编码时转换为北京时间。
    pub started_at: OffsetDateTime,
    /// 充电模式原码。
    pub mode: u8,
    /// 消费类型原码。
    pub consumer: u8,
    /// 实际充电档位从 1 开始，B3 编码时减一。
    pub band: u8,
    /// 本地金额，单位 0.1 元。
    pub debit_tenths: u8,
    /// 订单使用的卡号，非卡消费时为零。
    pub card: u32,
}

/// 编码 B3，状态 0xff 表示端口不存在。无活动订单时其余字段填零。
pub fn single_port_reply(
    session: [u8; 6],
    port: u8,
    status: u8,
    charge: Option<&PortChargeReport>,
) -> Result<Frame, FrameError> {
    let mut data = vec![0; 36];
    data[0] = port;
    data[1] = status;
    if let Some(charge) = charge {
        if port != charge.meter.port || !(1..=5).contains(&charge.band) {
            return Err(FrameError::Payload("B3 端口或档位"));
        }
        data[2..10].copy_from_slice(&charge.order);
        data[10..16].copy_from_slice(&encode_time(charge.started_at)?);
        data[16..19].copy_from_slice(&encode_duration(charge.meter.remaining_seconds)?);
        data[19] = charge.mode;
        data[20..23].copy_from_slice(&encode_duration(charge.meter.charged_seconds)?);
        data[23] = charge.consumer;
        data[24..26].copy_from_slice(&charge.meter.remaining_wh.to_le_bytes());
        data[26..28].copy_from_slice(&charge.meter.charged_wh.to_le_bytes());
        data[28..30].copy_from_slice(&charge.meter.power_deciwatts.to_le_bytes());
        data[30] = charge.band - 1;
        data[31] = charge.debit_tenths;
        data[32..36].copy_from_slice(&charge.card.to_le_bytes());
    }
    Ok(Frame {
        command: 0xb3,
        session,
        data,
    })
}
