//! 配置应答、远程控制结果及板端分档上报。

use crate::{Frame, FrameError, POWER_CONTROL_FAILURE, PortMeter};

pub const REMOTE_CONTROL_RESULT: u8 = 0xa3;
pub const BAND_REPORT: u8 = 0xc2;
const CONFIG_ACK: u8 = 0xc4;
const CONFIG_REPORT: u8 = 0xc6;
const POWER_REPLY: u8 = 0xe1;

/// A3 第一字节为控制类别，业务结果使用第二字节。
pub fn remote_result(frame: &Frame) -> Result<u8, FrameError> {
    match frame.data.as_slice() {
        [_, result] if frame.command == REMOTE_CONTROL_RESULT => Ok(*result),
        _ => Err(FrameError::Payload("A3 远程控制回执")),
    }
}

/// C2 只有剩余时间及当前功率，其他计量字段保留为协议转换的零值。
pub fn band_meter(frame: &Frame) -> Result<PortMeter, FrameError> {
    match frame.data.as_slice() {
        [
            port,
            _,
            _,
            _,
            minutes_low,
            minutes_high,
            _,
            power_low,
            power_high,
        ] if frame.command == BAND_REPORT && *port != 0 => Ok(PortMeter {
            port: *port,
            remaining_seconds: u32::from(u16::from_le_bytes([*minutes_low, *minutes_high])) * 60,
            power_deciwatts: u16::from_le_bytes([*power_low, *power_high]),
            charged_seconds: 0,
            remaining_wh: 0,
            charged_wh: 0,
        }),
        _ => Err(FrameError::Payload("C2 充电分档上报")),
    }
}

/// 提取已知配置回执（A7/C4/C6/E1）的诊断结果码；非配置指令返回 `None`。
///
/// 即使载荷异常也返回 `Some(0xff)` 以保留原始报文供排查：
/// - `0xA7`：载荷为单字节时 `0` 表示成功、非零统一记为 `1`；其他长度返回 `0xff`。
/// - `0xC4`：载荷为单字节时透传协议结果码；其他长度返回 `0xff`。
/// - `0xC6`：载荷为 33 或 42 字节参数表时返回 `0`；其他长度返回 `0xff`。
/// - `0xE1`：成功返回 `0`，业务失败返回 `1`，其余畸形载荷返回 `0xff`。
pub fn config_result(frame: &Frame) -> Option<u8> {
    let code = match frame.command {
        super::HEARTBEAT_SETTING_REPLY => match super::heartbeat_setting_accepted(frame) {
            Ok(true) => 0,
            Ok(false) => 1,
            Err(_) => 0xff,
        },
        CONFIG_ACK => match frame.data.as_slice() {
            [code] => *code,
            _ => 0xff,
        },
        CONFIG_REPORT => {
            // 附件一前 22 项为 33 字节五档表。双口八档插座再追加 9 字节，完整表为 42 字节。
            // 两种长度都表示参数已上报；其他长度沿用诊断码 0xff，不解析表内字段。
            if matches!(frame.data.len(), 33 | 42) {
                0
            } else {
                0xff
            }
        }
        POWER_REPLY => match frame.data.as_slice() {
            [kind, _, low, high, _, _]
                if *kind == 2 || u16::from_le_bytes([*low, *high]) == POWER_CONTROL_FAILURE =>
            {
                1
            }
            [0 | 1, 0, _, _, 0, 0] => 0,
            _ => 0xff,
        },
        _ => return None,
    };
    Some(code)
}
