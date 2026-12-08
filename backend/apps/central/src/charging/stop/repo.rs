//! 根据成功启动回执冻结首次停机截止点。

use backend_infra::mysql::begin_read_committed;
use serde::Serialize;
use sqlx::{MySql, MySqlPool, Row, Transaction};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};

pub(super) enum Error {
    NotCharging,
    PortIdentity,
    Lookup,
    Cutoff,
}

#[derive(Serialize)]
pub(super) struct Authorization {
    charge_order_id: u64,
    order_no: String,
    user_id: u64,
    device_id: String,
    port_no: u8,
    port_id: u64,
    start_command_id: String,
}

/// 核对归属、在充状态和成功启动回执，写入截止时间后授权。
// 与结算采用相同的订单行先于截止记录锁序，重试不延长已有截止点。
pub(super) async fn freeze_for_user(
    pool: &MySqlPool,
    order_no: &str,
    user_id: u64,
) -> Result<Authorization, Error> {
    let mut tx = pool.begin().await.map_err(|_| Error::Lookup)?;
    let reply = sqlx::query(
        "SELECT c.id, c.order_no, c.user_id, c.device_id, c.port_no, s.port_id, s.command_id \
         FROM charge_order c JOIN charge_start_receipt s ON s.charge_order_id = c.id AND s.success = TRUE \
         WHERE c.order_no = ? AND c.user_id = ? AND c.business_status = 'charging' AND c.deleted_at IS NULL \
         AND s.port_id IS NOT NULL LIMIT 1 FOR UPDATE OF c",
    ).bind(order_no).bind(user_id).try_map(|row: sqlx::mysql::MySqlRow| {
        Ok(Authorization {
            charge_order_id: row.try_get("id")?, order_no: row.try_get("order_no")?, user_id: row.try_get("user_id")?,
            device_id: row.try_get("device_id")?, port_no: row.try_get("port_no")?, port_id: row.try_get("port_id")?,
            start_command_id: row.try_get("command_id")?,
        })
    }).fetch_optional(&mut *tx).await.map_err(|_| Error::Lookup)?.ok_or(Error::NotCharging)?;
    if reply.port_id == 0 {
        return Err(Error::PortIdentity);
    }
    if reply.port_id > i64::MAX as u64 {
        return Err(Error::Lookup);
    }
    insert_cutoff(&mut tx, reply.charge_order_id, None, "stop_request", None)
        .await
        .map_err(|_| Error::Cutoff)?;
    tx.commit().await.map_err(|_| Error::Cutoff)?;
    Ok(reply)
}

/// 仍在充电才可首写截止点，使用和用户停机相同的订单行锁。
pub(super) async fn freeze_auto(
    pool: &MySqlPool,
    id: u64,
    at: OffsetDateTime,
    reason: &str,
    fee: Option<(i64, i64)>,
) -> Result<bool, sqlx::Error> {
    let mut tx = begin_read_committed(pool).await?;
    if charging_start(&mut tx, id).await?.is_none() {
        return Ok(false);
    }
    insert_cutoff(&mut tx, id, Some(at), reason, fee).await?;
    tx.commit().await?;
    Ok(true)
}

/// 锁定最新刷卡购买时长后再锁订单，防止续购与截止点同时生效。
pub(super) async fn freeze_card_deadline(
    pool: &MySqlPool,
    id: u64,
    now: OffsetDateTime,
) -> Result<bool, sqlx::Error> {
    let mut tx = begin_read_committed(pool).await?;
    let current: u16 = sqlx::query_scalar(
        "SELECT purchased_minutes FROM card_charge WHERE charge_order_id = ? FOR UPDATE",
    )
    .bind(id)
    .fetch_one(&mut *tx)
    .await?;
    let Some(start) = charging_start(&mut tx, id).await? else {
        return Ok(false);
    };
    let exists: bool = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM charge_billing_cutoff WHERE charge_order_id = ?)",
    )
    .bind(id)
    .fetch_one(&mut *tx)
    .await?;
    if exists {
        tx.commit().await?;
        return Ok(true);
    }
    let deadline = start + Duration::minutes(i64::from(current));
    if current == 0 || now < deadline {
        return Ok(false);
    }
    insert_cutoff(&mut tx, id, Some(deadline), "card_duration_exhausted", None).await?;
    tx.commit().await?;
    Ok(true)
}

async fn charging_start(
    tx: &mut Transaction<'_, MySql>,
    id: u64,
) -> Result<Option<OffsetDateTime>, sqlx::Error> {
    let started: Option<PrimitiveDateTime> = sqlx::query_scalar(
        "SELECT started_at FROM charge_order WHERE id = ? AND business_status = 'charging'
         AND started_at IS NOT NULL AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    )
    .bind(id)
    .fetch_optional(&mut **tx)
    .await?;
    Ok(started.map(PrimitiveDateTime::assume_utc))
}

async fn insert_cutoff(
    tx: &mut Transaction<'_, MySql>,
    id: u64,
    at: Option<OffsetDateTime>,
    reason: &str,
    fee: Option<(i64, i64)>,
) -> Result<(), sqlx::Error> {
    let at = at.map(|at| {
        let at = crate::database_time::utc_millis(at);
        PrimitiveDateTime::new(at.date(), at.time())
    });
    sqlx::query(
        "INSERT INTO charge_billing_cutoff (charge_order_id, cutoff_at, reason, electric_cents, service_cents)
         VALUES (?, COALESCE(?, UTC_TIMESTAMP(3)), ?, ?, ?)
         ON DUPLICATE KEY UPDATE charge_order_id = charge_order_id",
    )
    .bind(id)
    .bind(at)
    .bind(reason)
    .bind(fee.map(|(electric, _)| electric))
    .bind(fee.map(|(_, service)| service))
    .execute(&mut **tx)
    .await?;
    Ok(())
}
