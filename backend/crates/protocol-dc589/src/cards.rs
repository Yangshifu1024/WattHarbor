use crate::{Frame, FrameError};

/// 设备上报在线卡刷卡的 B6。
const CARD_SWIPE: u8 = 0xb6;
/// 平台回复刷卡拒绝的 BD。
pub const CARD_DENIED: u8 = 0xbd;
/// 设备查询卡余额的 D0。
const CARD_BALANCE_QUERY: u8 = 0xd0;
/// 平台回复卡余额的 D1。
pub const CARD_BALANCE_REPLY: u8 = 0xd1;

/// BD 和 D1 中共用的卡号、有效性与余额。
pub struct CardStatusReply {
    /// 在线卡编号。
    pub card: u32,
    /// 控制类型 0 表示卡有效。BD 即使卡有效也代表本次启动被拒绝。
    pub valid: bool,
    /// 卡余额，单位 0.1 元。
    pub balance_tenths: u16,
    /// BD 表示本次刷卡启动失败。
    pub denied: bool,
}

/// 编码零会话 B6。金额是设备本地配置，单位 0.1 元。保留位填零。
pub fn card_swipe(port: u8, card: u32, debit_tenths: u8) -> Result<Frame, FrameError> {
    if port == 0 || card == 0 || debit_tenths > 250 {
        return Err(FrameError::Payload("B6 刷卡端口、卡号或金额非法"));
    }
    let mut data = vec![0; 10];
    data[0] = port;
    data[1..5].copy_from_slice(&card.to_le_bytes());
    data[5] = debit_tenths;
    Ok(Frame {
        command: CARD_SWIPE,
        session: [0; 6],
        data,
    })
}

/// 编码零会话 D0。控制类型为 0，卡号必须非零。
pub fn card_balance_query(card: u32) -> Result<Frame, FrameError> {
    if card == 0 {
        return Err(FrameError::Payload("D0 卡号必须非零"));
    }
    let mut data = vec![0; 5];
    data[1..].copy_from_slice(&card.to_le_bytes());
    Ok(Frame {
        command: CARD_BALANCE_QUERY,
        session: [0; 6],
        data,
    })
}

/// 解码 BD 或 D1，长度或控制类型非法时返回字段错误。
pub fn card_status_reply(frame: &Frame) -> Result<CardStatusReply, FrameError> {
    let data = match (frame.command, frame.data.len()) {
        (CARD_DENIED, 9) | (CARD_BALANCE_REPLY, 7) => &frame.data[..7],
        _ => return Err(FrameError::Payload("BD/D1 卡状态应答长度")),
    };
    let &[status @ (0 | 1), a, b, c, d, low, high] = data else {
        return Err(FrameError::Payload("BD/D1 卡状态值"));
    };
    Ok(CardStatusReply {
        card: u32::from_le_bytes([a, b, c, d]),
        valid: status == 0,
        balance_tenths: u16::from_le_bytes([low, high]),
        denied: frame.command == CARD_DENIED,
    })
}
