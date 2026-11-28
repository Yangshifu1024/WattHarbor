use crate::{Frame, FrameError, connection::encode_temperature};

/// 设备主动上报本地故障的 C0。
pub const FAULT: u8 = 0xc0;
/// 平台确认故障上报的 C1。
pub const FAULT_ACK: u8 = 0xc1;

/// 编码 C0。端口故障使用 1 至 64，整机传感器告警使用 0xff。
pub fn fault_report(
    port: u8,
    code: u8,
    temperature_c: i16,
    voltage_v: u16,
) -> Result<Frame, FrameError> {
    let [low, high] = voltage_v.to_le_bytes();
    let frame = Frame {
        command: FAULT,
        session: [0; 6],
        data: vec![port, code, encode_temperature(temperature_c)?, low, high],
    };
    fault_port(&frame)?;
    Ok(frame)
}

/// 校验待发送 C0 的命令、长度、会话和故障码，返回报告的端口号。
pub fn fault_port(frame: &Frame) -> Result<u8, FrameError> {
    if frame.command == FAULT
        && frame.session == [0; 6]
        && let [port, code, _, _, _] = frame.data.as_slice()
        // 0x35 是现有 Go 模拟器故障场景的样本码。
        && matches!((port, code), (1..=64, 3 | 4 | 0x35) | (0xff, 0xaa | 0xbb | 0xcc))
    {
        return Ok(*port);
    }
    Err(FrameError::Payload("C0 故障报告"))
}

/// 仅返回成功 C1 确认的端口号。报告由设备主动发送，使用零会话号。
pub fn fault_ack(frame: &Frame) -> Option<u8> {
    match frame.data.as_slice() {
        [0, port @ (1..=64 | 0xff)] if frame.command == FAULT_ACK && frame.session == [0; 6] => {
            Some(*port)
        }
        _ => None,
    }
}
