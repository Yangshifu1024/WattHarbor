use thiserror::Error;

/// 帧起始字节，XOR 校验从它之后的 LEN 开始计算。
const START: u8 = 0xee;
/// LEN 包含命令、六字节会话号和校验和，固定开销为八字节。
const OVERHEAD: usize = 8;
/// SOP 与 LEN 自身的字节数，位于 LEN 指定的范围之外。
const PREFIX: usize = 2;

/// DC589 单帧的协议数据。
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct Frame {
    /// 指令码，决定载荷的字段布局。
    pub command: u8,
    /// 原始六字节会话号。主动上报可填零，应答回显请求会话号。
    pub session: [u8; 6],
    /// 载荷字节，不含命令、会话号及校验和，最长 247 字节。
    pub data: Vec<u8>,
}

/// 帧或指令载荷违反协议时的分类。
#[derive(Debug, Eq, PartialEq, Error)]
pub enum FrameError {
    /// 起始符错误或单帧输入比最短帧更短。
    #[error("DC589 帧头无效")]
    Header,
    /// LEN 不足、长度不一致或载荷超过上限。
    #[error("DC589 帧长无效")]
    Length,
    /// XOR 与帧尾的校验字节不一致。
    #[error("DC589 校验和不匹配")]
    Checksum,
    /// 命令、字段长度或字段值不符合对应载荷格式。
    #[error("DC589 载荷无效：{0}")]
    Payload(&'static str),
}

/// 编码完整帧，超过 247 字节载荷时返回 `Length`。
pub fn encode(frame: &Frame) -> Result<Vec<u8>, FrameError> {
    let payload_len = u8::try_from(frame.data.len()).map_err(|_| FrameError::Length)?;
    let len = payload_len
        .checked_add(OVERHEAD as u8)
        .ok_or(FrameError::Length)?;
    let mut raw = Vec::with_capacity(PREFIX + usize::from(len));
    raw.extend_from_slice(&[START, len, frame.command]);
    raw.extend_from_slice(&frame.session);
    raw.extend_from_slice(&frame.data);
    raw.push(checksum(&raw[1..]));
    Ok(raw)
}

/// 解码恰好一帧，校验起始符、LEN 和 XOR，并保留未知指令及原始载荷。
pub fn decode(raw: &[u8]) -> Result<Frame, FrameError> {
    if raw.len() < PREFIX + OVERHEAD {
        return Err(FrameError::Header);
    }
    if framed_length(raw)? != Some(raw.len()) {
        return Err(FrameError::Length);
    }
    let tail = raw.len() - 1;
    if checksum(&raw[1..tail]) != raw[tail] {
        return Err(FrameError::Checksum);
    }
    let mut session = [0; 6];
    session.copy_from_slice(&raw[3..9]);
    Ok(Frame {
        command: raw[2],
        session,
        data: raw[9..tail].to_vec(),
    })
}

/// 根据字节流开头的两字节读取单帧总长度，合法帧最多 257 字节。
/// 前缀尚未收齐返回 `None`，起始符或 LEN 有误直接返回错误。
pub(crate) fn framed_length(prefix: &[u8]) -> Result<Option<usize>, FrameError> {
    let [start, len, ..] = prefix else {
        return Ok(None);
    };
    if *start != START {
        return Err(FrameError::Header);
    }
    let len = usize::from(*len);
    if len < OVERHEAD {
        return Err(FrameError::Length);
    }
    Ok(Some(PREFIX + len))
}

/// 对 LEN 至载荷末尾逐字节异或，返回 SUM。
fn checksum(bytes: &[u8]) -> u8 {
    bytes.iter().fold(0, |sum, byte| sum ^ byte)
}
