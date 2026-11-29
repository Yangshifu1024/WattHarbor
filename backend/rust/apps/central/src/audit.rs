//! 管理写入的审计记录与业务事务一起提交。

use serde_json::Value;
use sqlx::{MySql, Transaction, types::Json};

pub(crate) struct Actor<'a> {
    pub id: u64,
    pub username: &'a str,
    pub client_ip: &'a str,
}

pub(crate) struct Change<'a> {
    pub module: &'a str,
    pub action: &'a str,
    pub target_id: u64,
    pub request_id: &'a str,
    pub before: Value,
    pub after: Value,
}

/// 将本次操作的服务端身份和变更快照写入 UTC 审计分区。
pub(crate) async fn append(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    change: Change<'_>,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "INSERT INTO audit_log (actor_id, actor_name, module, action, target_type, target_id,
         request_id, before_json, after_json, client_ip, created_month)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
         UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    )
    .bind(actor.id)
    .bind(actor.username)
    .bind(change.module)
    .bind(change.action)
    .bind(change.module)
    .bind(change.target_id.to_string())
    .bind(change.request_id.get(..64).unwrap_or(change.request_id))
    .bind(Json(change.before))
    .bind(Json(change.after))
    .bind(actor.client_ip)
    .execute(&mut **tx)
    .await?;
    Ok(())
}
