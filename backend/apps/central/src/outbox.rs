//! Central 的业务事件随领域事务写入，提交前不可发布。

use serde_json::Value;
use sqlx::{MySql, Transaction, types::Json};

/// 保留发布流、事件编号与 JSON 内容，重复事件由业务回执判定。
pub async fn append(
    tx: &mut Transaction<'_, MySql>,
    event: &str,
    stream: &str,
    envelope: Value,
) -> Result<(), sqlx::Error> {
    sqlx::query("INSERT INTO event_outbox (event_id, stream, envelope_json) VALUES (?, ?, ?)")
        .bind(event)
        .bind(stream)
        .bind(Json(envelope))
        .execute(&mut **tx)
        .await?;
    Ok(())
}
