//! 平台接收在线刷卡和余额查询时的线路字段。

use crate::{CARD_BALANCE_REPLY, CARD_DENIED, Frame, FrameError};

/// 设备在线刷卡时发送的 B6。
pub const CARD_SWIPE: u8 = 0xb6;
/// 设备查询卡余额时发送的 D0。
pub const CARD_BALANCE_REQUEST: u8 = 0xd0;

/// 平台钱包余额以分入参，设备只使用 0.1 元单位并受十六位字段上限约束。
pub fn card_balance_units(cents: i64) -> u16 {
    (cents / 10).clamp(0, i64::from(u16::MAX)) as u16
}

/// B6 上报的端口和卡号。扣费额只保留在原始报文中。
#[derive(Debug, Eq, PartialEq)]
pub struct CardSwipe {
    pub port: u8,
    pub number: u32,
}

/// 从 B6 提取硬件提供的端口和卡号。保留字段没有事件序号。
pub fn parse_card_swipe(frame: &Frame) -> Result<CardSwipe, FrameError> {
    if frame.command != CARD_SWIPE || frame.data.len() != 10 || frame.data[0] == 0 {
        return Err(FrameError::Payload("B6 刷卡上报"));
    }
    let number = u32::from_le_bytes(frame.data[1..5].try_into().expect("B6 卡号占四字节"));
    if number == 0 {
        return Err(FrameError::Payload("B6 卡号"));
    }
    Ok(CardSwipe {
        port: frame.data[0],
        number,
    })
}

/// D0 卡号可能为零，由调用方按无效卡规则回复。
pub fn parse_card_balance(frame: &Frame) -> Result<u32, FrameError> {
    match frame.data.as_slice() {
        [0, low, mid_low, mid_high, high] if frame.command == CARD_BALANCE_REQUEST => {
            Ok(u32::from_le_bytes([*low, *mid_low, *mid_high, *high]))
        }
        _ => Err(FrameError::Payload("D0 余额查询")),
    }
}

/// D1 回复余额，传入的余额单位为 0.1 元。无效卡报告零余额。
pub fn card_balance_reply(
    session: [u8; 6],
    number: u32,
    invalid: bool,
    balance: u16,
) -> Result<Frame, FrameError> {
    if number == 0 && !invalid {
        return Err(FrameError::Payload("D1 有效卡号"));
    }
    Ok(card_reply(
        CARD_BALANCE_REPLY,
        session,
        number,
        invalid,
        balance,
    ))
}

/// BD 回复刷卡拒绝。非无效卡的拒绝可带余额。
pub fn card_denied_reply(
    session: [u8; 6],
    number: u32,
    invalid: bool,
    balance: u16,
) -> Result<Frame, FrameError> {
    if number == 0 {
        return Err(FrameError::Payload("BD 卡号"));
    }
    let mut frame = card_reply(CARD_DENIED, session, number, invalid, balance);
    frame.data.extend([0, 0]);
    Ok(frame)
}

fn card_reply(command: u8, session: [u8; 6], number: u32, invalid: bool, balance: u16) -> Frame {
    let balance = if invalid { 0 } else { balance };
    let mut data = vec![u8::from(invalid)];
    data.extend(number.to_le_bytes());
    data.extend(balance.to_le_bytes());
    Frame {
        command,
        session,
        data,
    }
}
