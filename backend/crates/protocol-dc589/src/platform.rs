//! Gateway 使用的 DC589 注册、心跳和校时报文。

mod cards;
mod notices;

pub use cards::{
    CARD_BALANCE_REQUEST, CARD_SWIPE, CardSwipe, card_balance_reply, card_balance_units,
    card_denied_reply, parse_card_balance, parse_card_swipe,
};
pub use notices::{BAND_REPORT, REMOTE_CONTROL_RESULT, band_meter, config_result, remote_result};

use time::OffsetDateTime;

use crate::{CHARGE_END_ACK, FAULT, FAULT_ACK, HEARTBEAT_ACK, HEARTBEAT_SETTING, TIME_REPLY};
use crate::{
    DeviceTelemetry, Frame, FrameError, PortMeter,
    connection::{encode_time, parse_time},
};

/// 设备发起注册的 A0。
pub const REGISTER: u8 = 0xa0;
/// 设备上报心跳的 A4。
pub const HEARTBEAT: u8 = 0xa4;
/// 设备确认心跳设置的 A7。
pub const HEARTBEAT_SETTING_REPLY: u8 = 0xa7;
/// 设备请求平台时间的 A8。
pub const TIME_REQUEST: u8 = 0xa8;
/// 设备返回远程启动结果的 B8。
pub const START_RECEIPT: u8 = 0xb8;
/// 设备返回远程停止结果的 BA。
pub const STOP_RECEIPT: u8 = 0xba;
/// 设备主动上报充电结束的 BB。
pub const CHARGE_ENDED: u8 = 0xbb;

/// 注册报文中的设备身份与固件字段。
#[derive(Debug, Eq, PartialEq)]
pub struct Registration {
    /// 保留前导零的 16 位十进制板号。
    pub board_id: String,
    /// 硬件版本的原始八字节，协议未限定字符编码。
    pub hardware_version: [u8; 8],
    /// 软件标识的原始八字节，协议未限定字符编码。
    pub software_id: [u8; 8],
    /// 固件版本号，线路编码为小端整数。
    pub software_version: u16,
    /// 通信模块的 16 位大写十六进制标识。
    pub module_id: String,
    /// SIM 的 20 位大写十六进制标识。
    pub sim: String,
    /// 设备上报的原始信号值。
    pub signal: u8,
}

/// 一个 A4 心跳帧，包含设备身份和可选的扩展遥测。
#[derive(Debug, Eq, PartialEq)]
pub struct Heartbeat {
    /// 保留前导零的 16 位十进制板号。
    pub board_id: String,
    /// 通信模块的 16 位大写十六进制标识。
    pub module_id: String,
    /// 设备上报的原始信号值。
    pub signal: u8,
    /// 短心跳为 `None`，端口状态与计量使用扩展格式。
    pub telemetry: Option<HeartbeatTelemetry>,
}

/// A4 分片中的整机遥测、全部端口状态和本帧计量。
#[derive(Debug, Eq, PartialEq)]
pub struct HeartbeatTelemetry {
    /// 整机状态位、输入电压和温度。
    pub device: DeviceTelemetry,
    /// 按端口号顺序排列的原始状态码，索引零对应端口 1。
    pub port_states: Vec<u8>,
    /// 所有分片合计的充电端口数，可以大于本帧计量条数。
    pub charging_port_count: u8,
    /// 本帧携带的独立计量。缺失端口的数据不补零。
    pub meters: Vec<PortMeter>,
}

/// 解析 45 字节 A0。板号只允许十进制 BCD，模块及 SIM 兼容 A 至 F。
pub fn parse_registration(frame: &Frame) -> Result<Registration, FrameError> {
    let Ok(data) = <&[u8; 45]>::try_from(frame.data.as_slice()) else {
        return Err(FrameError::Payload("A0 注册报文"));
    };
    if frame.command != REGISTER {
        return Err(FrameError::Payload("A0 注册报文"));
    }
    Ok(Registration {
        board_id: decimal_identifier(&data[..8])?,
        hardware_version: data[8..16].try_into().expect("A0 硬件版本长度固定"),
        software_id: data[16..24].try_into().expect("A0 软件标识长度固定"),
        software_version: u16::from_le_bytes([data[24], data[25]]),
        module_id: identifier(&data[26..34]),
        sim: identifier(&data[34..44]),
        signal: data[44],
    })
}

/// 解析 A4 短心跳或扩展心跳。带多个分片时分别返回，不推断缺失测量。
pub fn parse_heartbeat(frame: &Frame) -> Result<Heartbeat, FrameError> {
    if frame.command != HEARTBEAT {
        return Err(FrameError::Payload("A4 心跳报文"));
    }
    let (prefix, rest) = frame
        .data
        .split_first_chunk::<17>()
        .ok_or(FrameError::Payload("A4 心跳报文"))?;
    Ok(Heartbeat {
        board_id: decimal_identifier(&prefix[..8])?,
        module_id: identifier(&prefix[8..16]),
        signal: prefix[16],
        telemetry: if rest.is_empty() {
            None
        } else {
            Some(parse_telemetry(rest)?)
        },
    })
}

/// 校验端口状态和逐条计量，并允许本帧只携带部分充电端口。
fn parse_telemetry(data: &[u8]) -> Result<HeartbeatTelemetry, FrameError> {
    let [
        status,
        volts_low,
        volts_high,
        temperature,
        port_count,
        tail @ ..,
    ] = data
    else {
        return Err(FrameError::Payload("A4 整机遥测"));
    };
    let ports = usize::from(*port_count);
    if !(1..=64).contains(&ports) || tail.len() <= ports {
        return Err(FrameError::Payload("A4 端口数"));
    }
    let (states, tail) = tail.split_at(ports);
    let (&total, meter_bytes) = tail.split_first().expect("已校验充电端口总数字段");
    let (records, remainder) = meter_bytes.as_chunks::<13>();
    if !remainder.is_empty() || records.len() > usize::from(total) || total > *port_count {
        return Err(FrameError::Payload("A4 充电端口计量长度"));
    }
    let mut seen = [false; 64];
    let mut meters = Vec::with_capacity(records.len());
    for record in records {
        let port = record[0];
        let remaining_seconds = record[3];
        let charged_seconds = record[6];
        if !(1..=*port_count).contains(&port)
            || std::mem::replace(&mut seen[usize::from(port - 1)], true)
            || remaining_seconds > 59
            || charged_seconds > 59
        {
            return Err(FrameError::Payload("A4 充电端口计量"));
        }
        meters.push(PortMeter {
            port,
            remaining_seconds: u32::from(u16::from_le_bytes([record[1], record[2]])) * 60
                + u32::from(remaining_seconds),
            charged_seconds: u32::from(u16::from_le_bytes([record[4], record[5]])) * 60
                + u32::from(charged_seconds),
            remaining_wh: u16::from_le_bytes([record[7], record[8]]),
            charged_wh: u16::from_le_bytes([record[9], record[10]]),
            power_deciwatts: u16::from_le_bytes([record[11], record[12]]),
        });
    }
    Ok(HeartbeatTelemetry {
        device: DeviceTelemetry {
            status: *status,
            voltage_v: u16::from_le_bytes([*volts_low, *volts_high]),
            temperature_c: i16::from(*temperature) - 50,
        },
        port_states: states.to_vec(),
        charging_port_count: total,
        meters,
    })
}

/// 将原始半字节转为大写十六进制，保留开头的零。
fn identifier(data: &[u8]) -> String {
    const DIGITS: &[u8; 16] = b"0123456789ABCDEF";
    let mut text = String::with_capacity(data.len() * 2);
    for byte in data {
        text.push(char::from(DIGITS[usize::from(byte >> 4)]));
        text.push(char::from(DIGITS[usize::from(byte & 0x0f)]));
    }
    text
}

/// 板号只接受十进制 BCD。
fn decimal_identifier(data: &[u8]) -> Result<String, FrameError> {
    if data.iter().any(|byte| byte >> 4 > 9 || byte & 0x0f > 9) {
        return Err(FrameError::Payload("板号 BCD"));
    }
    Ok(identifier(data))
}

/// 构造 A1 注册成功响应，使用平台新分配的会话号与北京时间。
pub fn registration_reply(session: [u8; 6], now: OffsetDateTime) -> Result<Frame, FrameError> {
    let mut data = vec![0];
    data.extend_from_slice(&encode_time(now)?);
    Ok(Frame {
        command: 0xa1,
        session,
        data,
    })
}

/// 构造 A5，回显收到的 A4 会话号。
pub fn heartbeat_reply(session: [u8; 6]) -> Frame {
    Frame {
        command: HEARTBEAT_ACK,
        session,
        data: vec![1],
    }
}

/// 构造 A6 下发心跳周期（秒）与全端口遥测开关，周期为零时返回错误。
pub fn set_heartbeat(session: [u8; 6], seconds: u16, telemetry: bool) -> Result<Frame, FrameError> {
    if seconds == 0 {
        return Err(FrameError::Payload("A6 心跳周期"));
    }
    let [low, high] = seconds.to_le_bytes();
    Ok(Frame {
        command: HEARTBEAT_SETTING,
        session,
        data: vec![low, high, u8::from(telemetry)],
    })
}

/// 解析 A7，零表示接受心跳设置，其他原码均表示拒绝。
pub fn heartbeat_setting_accepted(frame: &Frame) -> Result<bool, FrameError> {
    match frame.data.as_slice() {
        [code] if frame.command == HEARTBEAT_SETTING_REPLY => Ok(*code == 0),
        _ => Err(FrameError::Payload("A7 心跳设置确认")),
    }
}

/// 构造 A9，回显 A8 的会话号并返回平台当前北京时间。
pub fn clock_reply(session: [u8; 6], now: OffsetDateTime) -> Result<Frame, FrameError> {
    Ok(Frame {
        command: TIME_REPLY,
        session,
        data: encode_time(now)?.to_vec(),
    })
}

/// C0 告警保留设备提供的原始故障码与端口，0xff 为整机告警。
#[derive(Debug, Eq, PartialEq)]
pub struct FaultReport {
    pub port: u8,
    pub code: u8,
}

/// Go Gateway 接收任意五字节 C0，允许厂商扩展码和非零会话。
/// 温度、电压及未分类的字段由持久原始载荷保留。
pub fn parse_fault(frame: &Frame) -> Result<FaultReport, FrameError> {
    match frame.data.as_slice() {
        [port, code, _, _, _] if frame.command == FAULT => Ok(FaultReport {
            port: *port,
            code: *code,
        }),
        _ => Err(FrameError::Payload("C0 故障上报")),
    }
}

/// 构造 C1 成功确认，回显报告的会话及端口。
pub fn fault_reply(session: [u8; 6], port: u8) -> Frame {
    Frame {
        command: FAULT_ACK,
        session,
        data: vec![0, port],
    }
}

/// B8/BA 设备回执，命令会话号由外层帧承载。
#[derive(Debug, Eq, PartialEq)]
pub struct CommandReceipt {
    /// 报告中的端口号，需与已持久命令匹配才能更新状态。
    pub port: u8,
    /// 协议原始结果码，由命令类型解释。
    pub code: u8,
}

/// 解码固定两字节结果及端口。状态一致性由 Gateway 阶段校验。
pub fn parse_command_receipt(frame: &Frame) -> Result<CommandReceipt, FrameError> {
    match frame.data.as_slice() {
        [code, port] if matches!(frame.command, START_RECEIPT | STOP_RECEIPT) => {
            Ok(CommandReceipt {
                port: *port,
                code: *code,
            })
        }
        _ => Err(FrameError::Payload("B8/BA 指令回执")),
    }
}

/// BB 结束报告中业务读取的身份、时间和最终计量。
#[derive(Debug, Eq, PartialEq)]
pub struct EndReport {
    /// 端口号，从 1 开始。
    pub port: u8,
    /// 十六位十进制订单号，保留前导零。
    pub order: String,
    /// 设备报告的北京时间，精确到秒。
    pub started_at: OffsetDateTime,
    /// 设备报告的结束时间，必须不早于开始时间。
    pub ended_at: OffsetDateTime,
    /// 设备累计充电时长，单位秒。
    pub charged_seconds: u32,
    /// 设备累计用电量，单位 Wh。
    pub charged_wh: u16,
    /// 设备报告的功率，单位 0.1 W。
    pub power_deciwatts: u16,
    /// 设备停机原因码。
    pub stop_reason: u8,
    /// 消费类型，2 为扫码，3 为在线卡。
    pub consumer: u8,
}

/// 解码 44 字节 BB。金额等设备诊断数据由调用方保留原始载荷。
/// `data[41]` 为充电档位：1 至 5 为原五档，6 至 8 为双口八档插座的扩展档。0 沿用既有结束帧，大于 8 返回载荷错误。
pub fn parse_end_report(frame: &Frame) -> Result<EndReport, FrameError> {
    let Ok(data) = <&[u8; 44]>::try_from(frame.data.as_slice()) else {
        return Err(FrameError::Payload("BB 结束上报"));
    };
    if frame.command != CHARGE_ENDED
        || data[1] == 0
        || data[24] > 59
        || data[28] > 59
        || data[41] > 8
    {
        return Err(FrameError::Payload("BB 结束上报"));
    }
    let order = decimal_identifier(&data[2..10])?;
    let started_at = parse_time(&data[10..16])?;
    let ended_at = parse_time(&data[16..22])?;
    if ended_at < started_at {
        return Err(FrameError::Payload("BB 结束时间早于开始时间"));
    }
    Ok(EndReport {
        port: data[1],
        order,
        started_at,
        ended_at,
        charged_seconds: u32::from(u16::from_le_bytes([data[26], data[27]])) * 60
            + u32::from(data[28]),
        charged_wh: u16::from_le_bytes([data[32], data[33]]),
        power_deciwatts: u16::from_le_bytes([data[42], data[43]]),
        stop_reason: data[40],
        consumer: data[29],
    })
}

/// 构造 BC 成功确认，回显结束报告的会话及端口。
pub fn end_report_reply(session: [u8; 6], port: u8) -> Frame {
    Frame {
        command: CHARGE_END_ACK,
        session,
        data: vec![0, port],
    }
}

/// 普通启动指令只接受时长、电量或平台计费模式，在线卡必须携卡号和余额。
pub fn start_frame(session: [u8; 6], command: &crate::StartCommand) -> Result<Frame, FrameError> {
    if command.port == 0
        || command.quantity == 0
        || !matches!(command.mode, 0 | 1 | 4)
        || !crate::charge::is_bcd_order(command.order)
    {
        return Err(FrameError::Payload("B7 启动参数"));
    }
    let consumer = match command.consumer {
        3 if command.card != 0 => 3,
        0 | 2 if command.card == 0 && command.card_balance == 0 => 2,
        _ => return Err(FrameError::Payload("B7 消费类型或卡参数")),
    };
    let mut data = Vec::with_capacity(19);
    data.push(command.port);
    data.extend_from_slice(&command.order);
    data.extend([command.mode, consumer]);
    data.extend(command.quantity.to_le_bytes());
    data.extend(command.card.to_le_bytes());
    data.extend(command.card_balance.to_le_bytes());
    Ok(Frame {
        command: crate::START_CHARGE,
        session,
        data,
    })
}

/// 构造 B9，命令会话应在发送前持久化。
pub fn stop_frame(session: [u8; 6], port: u8) -> Result<Frame, FrameError> {
    if port == 0 {
        return Err(FrameError::Payload("B9 端口号"));
    }
    Ok(Frame {
        command: crate::STOP_CHARGE,
        session,
        data: vec![port],
    })
}
