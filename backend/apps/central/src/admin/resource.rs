//! 后台资源请求的精确编号和 JSON 解码。

use axum::{
    body::Bytes,
    extract::{
        Path,
        rejection::{BytesRejection, PathRejection},
    },
};
use serde::{
    Deserialize, Deserializer,
    de::{self, DeserializeOwned},
};
use serde_json::Value;

pub(super) fn resource_input<T: DeserializeOwned + Default>(
    body: Result<Bytes, BytesRejection>,
) -> Result<T, &'static str> {
    const INVALID: &str = "请求内容无效或包含未知字段";
    let bytes = body.map_err(|_| INVALID)?;
    let mut decoder = serde_json::Deserializer::from_slice(&bytes);
    let value = Option::<T>::deserialize(&mut decoder).map_err(|_| INVALID)?;
    decoder.end().map_err(|_| "请求只能包含一个 JSON 对象")?;
    Ok(value.unwrap_or_default())
}

pub(super) fn decimal_id<'de, D: Deserializer<'de>>(decoder: D) -> Result<u64, D::Error> {
    let parsed = match Value::deserialize(decoder)? {
        Value::String(value)
            if canonical_digits(&value) && (value.len() == 1 || !value.starts_with('0')) =>
        {
            value.parse().ok()
        }
        Value::Number(value) => value.as_u64().filter(|value| *value < (1 << 53)),
        _ => None,
    };
    parsed.ok_or_else(|| de::Error::custom("编号须为十进制字符串或安全整数"))
}

pub(super) fn path_id(path: Result<Path<String>, PathRejection>) -> Option<u64> {
    let Path(value) = path.ok()?;
    canonical_digits(&value)
        .then(|| value.parse().ok())
        .flatten()
        .filter(|value| *value != 0)
}

fn canonical_digits(value: &str) -> bool {
    !value.is_empty() && value.bytes().all(|byte| byte.is_ascii_digit())
}
