//! 同事务保存结束计量、释放中央端口占用、写入计费任务和业务 Outbox。

use backend_infra::mysql::begin_read_committed;
use serde_json::Value;
use sqlx::{MySqlPool, types::Json};
use time::PrimitiveDateTime;

use super::{EndMeter, EndResult};
use crate::{charging::lifecycle, outbox};

#[derive(Debug, thiserror::Error)]
pub(super) enum Error {
    #[error("结束回执与订单或既有计量冲突")]
    Conflict,
    #[error("结束回执持久化失败")]
    Storage(#[from] sqlx::Error),
    #[error("结束回执编码失败")]
    Json(#[from] serde_json::Error),
}

/// 按卡会话、订单次序加锁。仅对精确重放复用已保存的结果。
pub(super) async fn apply(pool: &MySqlPool, result: &EndResult) -> Result<bool, Error> {
    let mut tx = begin_read_committed(pool).await?;
    lifecycle::lock_card(&mut tx, result.charge_order_id).await?;
    let order = lifecycle::lock_order(&mut tx, result.charge_order_id, &result.order_no)
        .await?
        .ok_or(Error::Conflict)?;
    if order.device != result.device_id || order.port != result.port_no {
        return Err(Error::Conflict);
    }
    let receipt: Option<(String, Json<Value>)> = sqlx::query_as(
        "SELECT stop_command_id, meter_json FROM charge_end_receipt WHERE charge_order_id = ?",
    )
    .bind(result.charge_order_id)
    .fetch_optional(&mut *tx)
    .await?;
    if let Some((stop, Json(meter))) = receipt {
        let previous: EndMeter = serde_json::from_value(meter).map_err(|_| Error::Conflict)?;
        if stop != result.stop_command_id || previous != result.meter {
            return Err(Error::Conflict);
        }
        tx.commit().await?;
        return Ok(true);
    }
    if order.business_status != "charging"
        || order
            .started
            .is_none_or(|started| result.meter.ended_at < started.assume_utc())
    {
        return Err(Error::Conflict);
    }
    let start: Option<(String, bool, Option<u64>)> = sqlx::query_as(
        "SELECT command_id, success, port_id FROM charge_start_receipt WHERE charge_order_id = ?",
    )
    .bind(result.charge_order_id)
    .fetch_optional(&mut *tx)
    .await
    .map_err(|_| Error::Conflict)?;
    if !matches!(start, Some((command, true, Some(port))) if command == result.start_command_id && port == result.port_id)
    {
        return Err(Error::Conflict);
    }
    let at = PrimitiveDateTime::new(result.meter.ended_at.date(), result.meter.ended_at.time());
    sqlx::query("INSERT INTO charge_end_receipt (charge_order_id, stop_command_id, meter_json) VALUES (?, ?, ?)")
        .bind(result.charge_order_id).bind(&result.stop_command_id).bind(Json(&result.meter))
        .execute(&mut *tx).await?;
    sqlx::query("UPDATE card_charge SET active_port = NULL WHERE charge_order_id = ?")
        .bind(result.charge_order_id)
        .execute(&mut *tx)
        .await?;
    let watt_hours = result.meter.charged_wh;
    // Wh 到 kWh 为精确十进制转换，保留订单列要求的四位小数。
    let kwh = format!("{}.{:03}0", watt_hours / 1000, watt_hours % 1000);
    let transition = sqlx::query(
        "UPDATE charge_order SET business_status = 'completed', ended_at = ?, charged_kwh = ?, charged_seconds = ? \
         WHERE id = ? AND order_no = ? AND business_status = 'charging' AND deleted_at IS NULL",
    ).bind(at).bind(kwh).bind(result.meter.charged_seconds).bind(result.charge_order_id).bind(&result.order_no)
        .execute(&mut *tx).await?;
    if transition.rows_affected() != 1 {
        return Err(Error::Conflict);
    }
    let released = sqlx::query(
        "DELETE FROM active_port_charge WHERE port_id = ? AND device_id = ? AND port_no = ? AND charge_order_id = ?",
    ).bind(result.port_id).bind(&result.device_id).bind(result.port_no).bind(result.charge_order_id)
        .execute(&mut *tx).await?;
    if released.rows_affected() != 1 {
        return Err(Error::Conflict);
    }
    sqlx::query(
        "INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at) \
         VALUES (?, ?, 'charge_ended', 'gateway', 'device settlement frame accepted', ?)",
    ).bind(result.charge_order_id).bind(&result.stop_command_id).bind(at).execute(&mut *tx).await?;
    sqlx::query("INSERT INTO charge_billing_job (charge_order_id) VALUES (?)")
        .bind(result.charge_order_id)
        .execute(&mut *tx)
        .await?;
    outbox::append(
        &mut tx,
        &result.stop_command_id,
        "charge_ended_stream",
        serde_json::to_value(result)?,
    )
    .await?;
    tx.commit().await?;
    Ok(false)
}
