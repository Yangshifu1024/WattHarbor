//! 查询边界保留 UTC 时刻与既有 MySQL 参数的小数精度。

use time::{OffsetDateTime, UtcDateTime, format_description::well_known::Rfc3339};

pub(crate) fn parse(value: &str) -> Result<Option<UtcDateTime>, ()> {
    if value.is_empty() {
        return Ok(None);
    }
    OffsetDateTime::parse(value, &Rfc3339)
        .map_err(|_| ())?
        .checked_to_utc()
        .map(Some)
        .ok_or(())
}

/// 与 Go 驱动相同，向 MySQL 绑定含完整小数位的 UTC 时间字符串。
pub(crate) fn mysql_date(value: UtcDateTime) -> String {
    let (hour, minute, second, nanos) = value.as_hms_nano();
    format!(
        "{} {hour:02}:{minute:02}:{second:02}.{nanos:09}",
        value.date()
    )
}
