use time::{Date, Month, OffsetDateTime, PrimitiveDateTime, Time, UtcOffset};

use crate::{Frame, FrameError, PortMeter, charge::encode_duration};

/// DC589 民用时间固定为 UTC+08:00。
const BEIJING: UtcOffset = match UtcOffset::from_hms(8, 0, 0) {
    Ok(offset) => offset,
    Err(_) => panic!("UTC+08:00 是有效偏移"),
};

/// 平台收到心跳后发送的确认指令 A5。
pub const HEARTBEAT_ACK: u8 = 0xa5;
/// 平台下发心跳周期及遥测开关的指令 A6。
pub const HEARTBEAT_SETTING: u8 = 0xa6;
/// 平台回答 A8 校时请求的指令 A9。
pub const TIME_REPLY: u8 = 0xa9;
/// 平台下发复位或升级的 A2。
pub const REMOTE_CONTROL: u8 = 0xa2;
/// 平台查询整机各端口状态的 B0。
pub const ALL_PORTS_QUERY: u8 = 0xb0;

/// 判断 A2 是否为 Go 模拟板接受的复位请求。
pub fn reboot_requested(frame: &Frame) -> bool {
    frame.command == REMOTE_CONTROL
        && matches!(frame.data.as_slice(), [1, 0, _, _, _, _, _, _, _, _])
}

/// 模拟板在注册与心跳中的设备身份。
pub struct DeviceIdentity<'a> {
    /// 16 位十进制板号，前导零须保留。
    pub board_id: &'a str,
    /// 硬件版本，在线路上占八个原始字节。
    pub hardware_version: &'a str,
    /// 软件标识，在线路上占八个原始字节。
    pub software_id: &'a str,
    /// 软件版本号，线路编码为两字节小端整数。
    pub software_version: u16,
    /// 模块编号，占 16 个十进制或十六进制字符。
    pub module_id: &'a str,
    /// SIM 编号，占 20 个十进制或十六进制字符。
    pub sim: &'a str,
    /// 设备上报的原始信号值。
    pub signal: u8,
}

/// 平台 A1 注册响应中的结果和校时数据。
#[derive(Debug)]
pub struct RegisterReply {
    /// 0 表示已联网，1 表示离线，其他非零值是平台返回的拒绝码。
    pub status: u8,
    /// 已联网时为平台下发的北京时间，精度为秒。
    /// 离线且时间六字节全零时没有校时，此时为 `None`。
    pub server_time: Option<OffsetDateTime>,
}

/// 平台 A6 指定的心跳周期与端口遥测开关。
#[derive(Debug)]
pub struct HeartbeatSetting {
    /// 心跳周期，单位秒。零表示周期无效，A7 应拒绝。
    pub seconds: u16,
    /// 为真时在 A4 中携带端口状态。
    pub port_status: bool,
}

/// 扩展 A4 中的整机传感器读数。
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct DeviceTelemetry {
    /// 整机状态位。位 0 为高温、位 1 为烟雾、位 2 为输入电压异常，可同时为 1。
    /// 位掩码见 `HIGH_TEMPERATURE`、`SMOKE` 和 `INPUT_VOLTAGE`。位 3 至 7 为预留。
    pub status: u8,
    /// 输入电压，单位 V。
    pub voltage_v: u16,
    /// 温度，范围 -50 至 205 °C，线路编码为摄氏度加 50。
    pub temperature_c: i16,
}

impl DeviceTelemetry {
    /// 位 0：高温。该位为 0 表示高温已恢复。
    pub const HIGH_TEMPERATURE: u8 = 0b0000_0001;
    /// 位 1：烟雾报警。该位为 0 表示烟雾已恢复。
    pub const SMOKE: u8 = 0b0000_0010;
    /// 位 2：输入电压异常。该位为 0 表示电压异常已恢复。
    pub const INPUT_VOLTAGE: u8 = 0b0000_0100;
}

impl Default for DeviceTelemetry {
    fn default() -> Self {
        Self {
            status: 0,
            voltage_v: 220,
            temperature_c: 25,
        }
    }
}

/// 编码 A0 的 45 字节注册数据，字段宽度或标识字符错误时返回 `Payload`。
pub fn register(identity: &DeviceIdentity<'_>) -> Result<Frame, FrameError> {
    if identity.hardware_version.len() != 8 || identity.software_id.len() != 8 {
        return Err(FrameError::Payload("硬件版本和软件标识必须各占八字节"));
    }
    let mut data = Vec::with_capacity(45);
    data.extend_from_slice(&board_id(identity.board_id)?);
    data.extend_from_slice(identity.hardware_version.as_bytes());
    data.extend_from_slice(identity.software_id.as_bytes());
    data.extend_from_slice(&identity.software_version.to_le_bytes());
    data.extend_from_slice(&pack_identifier::<8>(identity.module_id, "模块号")?);
    data.extend_from_slice(&pack_identifier::<10>(identity.sim, "SIM 号")?);
    data.push(identity.signal);
    Ok(Frame {
        command: 0xa0,
        session: [0; 6],
        data,
    })
}

/// 解码 A1 的联网结果和平台时间。调用方可从帧头读取平台分配的会话号。
/// 载荷须为 1 字节结果加 6 字节时间，命令不是 A1 时返回 `Payload`。
/// 已联网时校验北京时间，月份 0 或非法 BCD 返回错误。
/// 结果为 1 且时间六字节全零时表示离线、没有校时，不把月份 0 当成失败；时间不是全零时仍校验。
pub fn register_reply(frame: &Frame) -> Result<RegisterReply, FrameError> {
    let [status, clock @ ..] = frame.data.as_slice() else {
        return Err(FrameError::Payload("A1 注册应答"));
    };
    if frame.command != 0xa1 {
        return Err(FrameError::Payload("A1 注册应答"));
    }
    // 协议规定离线态时间发全零。全零的月份是 0，不能走在线校时解析。
    let server_time = if *status == 1 && clock == [0; 6].as_slice() {
        None
    } else {
        Some(parse_time(clock)?)
    };
    Ok(RegisterReply {
        status: *status,
        server_time,
    })
}

/// 构造使用零会话号的 A8 校时请求，六字节载荷按现有设备行为填零。
pub fn time_request() -> Frame {
    Frame {
        command: 0xa8,
        session: [0; 6],
        data: vec![0; 6],
    }
}

/// 读取 A9 平台时间，错误命令或不合法的 BCD 民用时间返回 `Payload`。
pub fn time_reply(frame: &Frame) -> Result<OffsetDateTime, FrameError> {
    if frame.command != TIME_REPLY {
        return Err(FrameError::Payload("A9 校时应答"));
    }
    parse_time(&frame.data)
}

/// 构造空闲板的 A4。`None` 发送短格式，`Some` 上报 1 至 64 个空闲端口。
/// 扩展格式使用现有模拟板默认的 220 V、25 °C、正常整机状态和零充电端口。
pub fn idle_heartbeat(
    identity: &DeviceIdentity<'_>,
    ports: Option<u8>,
) -> Result<Frame, FrameError> {
    let data = heartbeat_prefix(identity)?;
    match ports {
        Some(count) if (1..=64).contains(&count) => Ok(heartbeat_frame(encode_port_telemetry(
            data,
            DeviceTelemetry::default(),
            &[0; 64][..usize::from(count)],
            0,
            &[],
        )?)),
        Some(_) => Err(FrameError::Payload("心跳端口数必须为 1 至 64")),
        None => Ok(heartbeat_frame(data)),
    }
}

/// 使用默认整机读数构造 A4 扩展心跳。
pub fn port_heartbeats(
    identity: &DeviceIdentity<'_>,
    states: &[u8],
    meters: &[PortMeter],
) -> Result<Vec<Frame>, FrameError> {
    port_heartbeats_with_telemetry(identity, DeviceTelemetry::default(), states, meters)
}

/// 构造携带实际读数的 A4 扩展心跳。每帧附带全部端口状态，至多编码十条计量。
/// `states` 含 1 至 64 个端口状态。计量端口越界或重复时返回错误。
pub fn port_heartbeats_with_telemetry(
    identity: &DeviceIdentity<'_>,
    device: DeviceTelemetry,
    states: &[u8],
    meters: &[PortMeter],
) -> Result<Vec<Frame>, FrameError> {
    Ok(
        port_telemetry_packets(heartbeat_prefix(identity)?, device, states, meters)?
            .into_iter()
            .map(heartbeat_frame)
            .collect(),
    )
}

/// 生成 B0 对应的 B1。0xFE 请求只返回整机读数及端口状态。
pub fn all_ports_reply(
    request: &Frame,
    device: DeviceTelemetry,
    states: &[u8],
    meters: &[PortMeter],
) -> Result<Vec<Frame>, FrameError> {
    if request.command != ALL_PORTS_QUERY {
        return Ok(Vec::new());
    }
    let packets = match request.data.as_slice() {
        [0] => port_telemetry_packets(Vec::new(), device, states, meters)?,
        [0xfe] => {
            let mut packets = port_telemetry_packets(Vec::new(), device, states, &[])?;
            packets[0].pop(); // 精简状态没有充电端口总数。
            packets
        }
        _ => return Ok(Vec::new()),
    };
    Ok(packets
        .into_iter()
        .map(|data| Frame {
            command: 0xb1,
            session: request.session,
            data,
        })
        .collect())
}

/// A4 与 B1 共用的整机状态及充电端口分片。
fn port_telemetry_packets(
    prefix: Vec<u8>,
    device: DeviceTelemetry,
    states: &[u8],
    meters: &[PortMeter],
) -> Result<Vec<Vec<u8>>, FrameError> {
    let ports = states.len();
    if !(1..=64).contains(&ports) || meters.len() > ports {
        return Err(FrameError::Payload("A4/B1 端口数"));
    }
    let mut seen = [false; 64];
    for meter in meters {
        let port = usize::from(meter.port);
        if !(1..=ports).contains(&port) || std::mem::replace(&mut seen[port - 1], true) {
            return Err(FrameError::Payload("A4/B1 充电端口编号"));
        }
    }
    if meters.is_empty() {
        return Ok(vec![encode_port_telemetry(prefix, device, states, 0, &[])?]);
    }
    meters
        .chunks(10)
        .map(|chunk| {
            encode_port_telemetry(prefix.clone(), device, states, meters.len() as u8, chunk)
        })
        .collect()
}

/// 编码 A4 的板号、通信模块号和信号强度，短心跳到此结束。
fn heartbeat_prefix(identity: &DeviceIdentity<'_>) -> Result<Vec<u8>, FrameError> {
    let mut data = Vec::with_capacity(17);
    data.extend_from_slice(&board_id(identity.board_id)?);
    data.extend_from_slice(&pack_identifier::<8>(identity.module_id, "模块号")?);
    data.push(identity.signal);
    Ok(data)
}

/// 附加整机信息、端口状态和本帧计量。`charged_total` 是所有分片的总充电端口数。
fn encode_port_telemetry(
    mut data: Vec<u8>,
    device: DeviceTelemetry,
    states: &[u8],
    charged_total: u8,
    meters: &[PortMeter],
) -> Result<Vec<u8>, FrameError> {
    let voltage = device.voltage_v.to_le_bytes();
    let temperature = encode_temperature(device.temperature_c)?;
    data.extend_from_slice(&[
        device.status,
        voltage[0],
        voltage[1],
        temperature,
        states.len() as u8,
    ]);
    data.extend_from_slice(states);
    data.push(charged_total);
    for meter in meters {
        data.push(meter.port);
        data.extend_from_slice(&encode_duration(meter.remaining_seconds)?);
        data.extend_from_slice(&encode_duration(meter.charged_seconds)?);
        data.extend_from_slice(&meter.remaining_wh.to_le_bytes());
        data.extend_from_slice(&meter.charged_wh.to_le_bytes());
        data.extend_from_slice(&meter.power_deciwatts.to_le_bytes());
    }
    Ok(data)
}

/// 将 -50 至 205 °C 转为 A4 和 C0 共用的单字节温度。
pub(crate) fn encode_temperature(celsius: i16) -> Result<u8, FrameError> {
    u8::try_from(i32::from(celsius) + 50).map_err(|_| FrameError::Payload("DC589 温度超出范围"))
}

/// 将给定载荷包装为设备主动上报的零会话 A4。
fn heartbeat_frame(data: Vec<u8>) -> Frame {
    Frame {
        command: 0xa4,
        session: [0; 6],
        data,
    }
}

/// 校验 A5 应答表示平台已收到心跳。
pub fn heartbeat_ack(frame: &Frame) -> Result<(), FrameError> {
    if frame.command != HEARTBEAT_ACK || frame.data != [1] {
        return Err(FrameError::Payload("A5 心跳确认"));
    }
    Ok(())
}

/// 解码固定三字节的 A6，按 Go 协议实现将遥测开关 1 解释为启用。
pub fn heartbeat_setting(frame: &Frame) -> Result<HeartbeatSetting, FrameError> {
    let [low, high, flag] = frame.data.as_slice() else {
        return Err(FrameError::Payload("A6 心跳设置"));
    };
    if frame.command != HEARTBEAT_SETTING {
        return Err(FrameError::Payload("A6 心跳设置"));
    }
    Ok(HeartbeatSetting {
        seconds: u16::from_le_bytes([*low, *high]),
        port_status: *flag == 1,
    })
}

/// 构造 A7，回显 A6 的会话号，周期为零时返回失败码 1。
pub fn heartbeat_setting_reply(session: [u8; 6], setting: &HeartbeatSetting) -> Frame {
    Frame {
        command: 0xa7,
        session,
        data: vec![u8::from(setting.seconds == 0)],
    }
}

/// 将长度为 16 的十进制字符编码为八字节 BCD。
fn board_id(value: &str) -> Result<[u8; 8], FrameError> {
    if !value.bytes().all(|byte| byte.is_ascii_digit()) {
        return Err(FrameError::Payload("板号必须为 16 位十进制数字"));
    }
    pack_identifier(value, "板号必须为 16 位十进制数字")
}

/// 编码板号或允许包含 A–F 的模块/SIM 标识，长度不够或非法字符返回字段错误。
fn pack_identifier<const N: usize>(
    value: &str,
    field: &'static str,
) -> Result<[u8; N], FrameError> {
    if value.len() != N * 2 {
        return Err(FrameError::Payload(field));
    }
    let mut result = [0; N];
    let (pairs, _) = value.as_bytes().as_chunks::<2>();
    for (out, &[high, low]) in result.iter_mut().zip(pairs) {
        let high = char::from(high)
            .to_digit(16)
            .ok_or(FrameError::Payload(field))?;
        let low = char::from(low)
            .to_digit(16)
            .ok_or(FrameError::Payload(field))?;
        *out = ((high << 4) | low) as u8;
    }
    Ok(result)
}

/// 解析 YYMMDDhhmmss 的 BCD 北京时间，协议年份落在 2000 至 2099 年。
pub(crate) fn parse_time(data: &[u8]) -> Result<OffsetDateTime, FrameError> {
    let fields = <[u8; 6]>::try_from(data).map_err(|_| FrameError::Payload("时间长度"))?;
    let mut decoded = [0; 6];
    for (value, byte) in decoded.iter_mut().zip(fields) {
        let (high, low) = (byte >> 4, byte & 0x0f);
        if high > 9 || low > 9 {
            return Err(FrameError::Payload("时间 BCD"));
        }
        *value = high * 10 + low;
    }
    let [year, month, day, hour, minute, second] = decoded;
    let month = Month::try_from(month).map_err(|_| FrameError::Payload("无效设备月份"))?;
    let date = Date::from_calendar_date(2000 + i32::from(year), month, day)
        .map_err(|_| FrameError::Payload("无效设备日期"))?;
    let time =
        Time::from_hms(hour, minute, second).map_err(|_| FrameError::Payload("无效设备时分秒"))?;
    Ok(PrimitiveDateTime::new(date, time).assume_offset(BEIJING))
}

/// 将时刻编码为北京时间 YYMMDDhhmmss 的 BCD，年份超出 2000 至 2099 时返回错误。
pub(crate) fn encode_time(at: OffsetDateTime) -> Result<[u8; 6], FrameError> {
    let at = at.to_offset(BEIJING);
    let year = u8::try_from(at.year() - 2000)
        .ok()
        .filter(|year| *year <= 99)
        .ok_or(FrameError::Payload("设备时间年份"))?;
    Ok([
        year,
        u8::from(at.month()),
        at.day(),
        at.hour(),
        at.minute(),
        at.second(),
    ]
    .map(|value| ((value / 10) << 4) | (value % 10)))
}
