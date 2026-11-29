use std::io;

use bytes::{Buf, BytesMut};
use thiserror::Error;
use tokio_util::codec::{Decoder, Encoder};

use crate::{Frame, FrameError, decode, encode, frame::framed_length};

/// 从 TCP 字节流拆分 DC589 帧，短读时保留缓冲区，坏帧由会话调用方断开。
pub struct Codec;

/// 区分坏帧与传输故障，供会话在断开时分类。
#[derive(Debug, Error)]
pub enum CodecError {
    /// 帧头、长度、校验或载荷错误。
    #[error(transparent)]
    Frame(#[from] FrameError),
    /// 读写失败或连接在半帧中结束。
    #[error(transparent)]
    Io(#[from] io::Error),
}

impl Decoder for Codec {
    type Item = Frame;
    type Error = CodecError;

    /// 解出一帧后仅消耗该帧，后续完整帧留给下一次读取。
    fn decode(&mut self, src: &mut BytesMut) -> Result<Option<Frame>, Self::Error> {
        let Some(len) = framed_length(src)? else {
            return Ok(None);
        };
        if src.len() < len {
            return Ok(None);
        }
        let frame = decode(&src[..len])?;
        src.advance(len);
        Ok(Some(frame))
    }

    /// 空缓冲表示正常断开，有剩余字节时报告半帧读到 EOF。
    fn decode_eof(&mut self, src: &mut BytesMut) -> Result<Option<Frame>, Self::Error> {
        let frame = self.decode(src)?;
        if frame.is_none() && !src.is_empty() {
            return Err(io::Error::new(io::ErrorKind::UnexpectedEof, "DC589 半帧断开").into());
        }
        Ok(frame)
    }
}

impl Encoder<Frame> for Codec {
    type Error = CodecError;

    /// 将一帧追加到写缓冲，编码失败时保留写缓冲原内容。
    fn encode(&mut self, item: Frame, dst: &mut BytesMut) -> Result<(), Self::Error> {
        dst.extend_from_slice(&encode(&item)?);
        Ok(())
    }
}
