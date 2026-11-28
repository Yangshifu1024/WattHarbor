//! Go 和 Rust 共用数据库 Snowflake 序列。

use sqlx::{MySql, Transaction};
use time::OffsetDateTime;

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("Snowflake 时钟或状态无效")]
    Clock,
    #[error("Snowflake 事务读写失败")]
    Storage(#[from] sqlx::Error),
}

/// 与 Go 共用 `snowflake_state`，节点号固定为 0，用户和支付单共用，锁一直持有到调用方事务提交。
pub(crate) async fn next(tx: &mut Transaction<'_, MySql>) -> Result<u64, Error> {
    let (last, sequence) = sqlx::query_as(
        "SELECT last_millisecond, sequence FROM snowflake_state WHERE id = 1 FOR UPDATE",
    )
    .fetch_one(&mut **tx)
    .await?;
    let unix_millis = OffsetDateTime::now_utc()
        .unix_timestamp_nanos()
        .div_euclid(1_000_000);
    let millis = u64::try_from(unix_millis - 1_577_836_800_000).map_err(|_| Error::Clock)?;
    let (millis, sequence) = advance(last, sequence, millis)?;
    sqlx::query("UPDATE snowflake_state SET last_millisecond = ?, sequence = ? WHERE id = 1")
        .bind(millis)
        .bind(sequence)
        .execute(&mut **tx)
        .await?;
    Ok((millis << 22) | u64::from(sequence))
}

fn advance(last: u64, sequence: u16, now: u64) -> Result<(u64, u16), Error> {
    const MAX_MILLIS: u64 = (1 << 41) - 1;
    const MAX_SEQUENCE: u16 = (1 << 12) - 1;
    if now == 0 || last > MAX_MILLIS || sequence > MAX_SEQUENCE {
        return Err(Error::Clock);
    }
    let (millis, sequence) = if now > last {
        (now, 0)
    } else if sequence < MAX_SEQUENCE {
        (last, sequence + 1)
    } else {
        (last + 1, 0)
    };
    if millis > MAX_MILLIS {
        Err(Error::Clock)
    } else {
        Ok((millis, sequence))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn snowflake_preserves_go_clock_rollback_and_rollover() {
        assert_eq!(advance(101, 5, 100).unwrap(), (101, 6));
        assert_eq!(advance(101, 4095, 101).unwrap(), (102, 0));
        assert_eq!(advance(100, 100, 101).unwrap(), (101, 0));
        assert!(advance((1 << 41) - 1, 4095, 101).is_err());
    }
}
