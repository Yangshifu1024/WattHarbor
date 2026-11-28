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

/// DC589 故障码对应治理侧的指标、级别和中文说明。
pub fn alert_description(port: u8, code: u8) -> (String, &'static str, String) {
    match (port, code) {
        (0xff, 0xbb) => ("smoke".into(), "fatal", "设备上报烟雾告警（0xBB）".into()),
        (0xff, 0xaa) => (
            "high_temperature".into(),
            "critical",
            "设备上报高温告警（0xAA）".into(),
        ),
        (0xff, code) => (
            "device_fault".into(),
            "critical",
            format!("设备上报故障（0x{code:02X}）"),
        ),
        (port, code) => (
            format!("port_fault_{port}"),
            "critical",
            format!("端口 {port} 上报故障（0x{code:02X}）"),
        ),
    }
}

/// 设备级和端口级恢复均要求收到端口状态，设备级另需明确的正常状态。
pub fn alert_recovered(metric: &str, device_status: Option<u8>, ports: &[u8]) -> bool {
    if matches!(metric, "smoke" | "high_temperature" | "device_fault") {
        return device_status == Some(0);
    }
    metric
        .strip_prefix("port_fault_")
        .unwrap_or(metric)
        .parse::<usize>()
        .ok()
        .and_then(|port| port.checked_sub(1))
        .and_then(|index| ports.get(index))
        .is_some_and(|state| *state <= 2)
}
