//! 使用已入账的费用回执出账，并恢复缺少账单的历史订单。

use anyhow::{Context, Result};
use backend_infra::mysql::begin_read_committed;
use serde_json::Value;
use sqlx::{MySqlPool, Row, mysql::MySqlRow, types::Json};
use time::PrimitiveDateTime;

use super::{Error, event_id_for, utc_now};

struct Order {
    user: u64,
    device: String,
    port: u8,
    payment: Option<u64>,
    energy: Option<String>,
    seconds: Option<u32>,
    started: Option<PrimitiveDateTime>,
    discount: i64,
}

/// 每轮最多恢复 50 份。费用已入账时，补账单不改动支付和退款。
pub(super) async fn recover(pool: &MySqlPool) -> Result<()> {
    let ids: Vec<u64> = sqlx::query_scalar(
        "SELECT c.id FROM charge_fee_receipt f JOIN charge_order c ON c.id = f.charge_order_id AND c.deleted_at IS NULL \
         WHERE CAST(JSON_UNQUOTE(JSON_EXTRACT(f.result_json, '$.total_cents')) AS SIGNED) > 0 \
         AND NOT EXISTS (SELECT 1 FROM charge_bill b WHERE b.charge_order_id = c.id) \
         ORDER BY c.id LIMIT 50",
    ).fetch_all(pool).await.context("读取缺失的账单")?;
    let mut first = None;
    for id in ids {
        if let Err(error) = issue(pool, id).await {
            first.get_or_insert_with(|| anyhow::Error::new(error).context("生成充电账单失败"));
        }
    }
    first.map_or(Ok(()), Err)
}

async fn issue(pool: &MySqlPool, id: u64) -> Result<(), Error> {
    let payment: Option<u64> = sqlx::query_scalar(
        "SELECT payment_order_id FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1",
    )
    .bind(id)
    .fetch_one(pool)
    .await?;
    let mut tx = begin_read_committed(pool).await?;
    // 先锁支付再锁订单，与退款同步顺序一致。refund_cents 记下当时的 refunded_cents，单位分。
    // 微信差额在渠道成功前常为 0。成功入账事务把已签发账单对齐到累计已退，不在这里等待退款终态。
    let (paid, refunded): (i64, i64) = if let Some(payment) = payment {
        sqlx::query_as(
            "SELECT paid_cents, refunded_cents FROM payment_order WHERE id = ? FOR SHARE",
        )
        .bind(payment)
        .fetch_one(&mut *tx)
        .await?
    } else {
        (0, 0)
    };
    let order = sqlx::query(
        "SELECT user_id, device_id, port_no, payment_order_id, CAST(charged_kwh AS CHAR) AS energy, charged_seconds, started_at, discount_cents \
         FROM charge_order WHERE id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    ).bind(id).try_map(|row: MySqlRow| Ok(Order {
        user: row.try_get("user_id")?,
        device: row.try_get("device_id")?, port: row.try_get("port_no")?,
        payment: row.try_get("payment_order_id")?, energy: row.try_get("energy")?,
        seconds: row.try_get("charged_seconds")?, started: row.try_get("started_at")?,
        discount: row.try_get("discount_cents")?,
    })).fetch_one(&mut *tx).await?;
    if order.payment != payment || paid < 0 || refunded < 0 || refunded > paid || order.discount < 0
    {
        return Err(Error::Conflict);
    }
    let exists: bool =
        sqlx::query_scalar("SELECT EXISTS (SELECT 1 FROM charge_bill WHERE charge_order_id = ?)")
            .bind(id)
            .fetch_one(&mut *tx)
            .await?;
    if exists {
        return Ok(());
    }
    let receipt: Option<(Json<Value>, i64)> = sqlx::query_as(
        "SELECT result_json, shortfall_cents FROM charge_fee_receipt WHERE charge_order_id = ?",
    )
    .bind(id)
    .fetch_optional(&mut *tx)
    .await?;
    let Some((Json(result), shortfall)) = receipt else {
        return Ok(());
    };
    let Some((electric, service, total)) = fees(&result) else {
        return Ok(());
    };
    // 欠款按优惠后的现金应付比较实付。标价高于实付但已被券覆盖时，不把优惠记成用户欠款。
    let due = total.saturating_sub(order.discount).max(0);
    let shortfall = if shortfall <= 0 && due > paid {
        due - paid
    } else {
        shortfall
    };
    let bill = format!("BILL{id:020}");
    let now = utc_now();
    let issued = order.started.unwrap_or(now);
    let month = issued.date().replace_day(1).map_err(|_| Error::Conflict)?;
    sqlx::query(
        "INSERT INTO charge_bill (bill_no, charge_order_id, payment_order_id, user_id, device_id, port_no, \
         electric_cents, service_cents, total_cents, prepaid_cents, refund_cents, shortfall_cents, \
         charged_kwh, charged_seconds, status, issued_at, created_month) \
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'issued', ?, ?)",
    ).bind(&bill).bind(id).bind(order.payment).bind(order.user).bind(&order.device).bind(order.port)
        .bind(electric).bind(service).bind(total).bind(paid).bind(refunded).bind(shortfall)
        .bind(order.energy).bind(order.seconds).bind(issued).bind(month).execute(&mut *tx).await?;
    let event = event_id_for("bill-issued", &bill);
    let detail = format!("bill={bill} total={total} prepaid={paid} shortfall={shortfall}");
    sqlx::query(
        "INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at) \
         VALUES (?, ?, 'bill_issued', 'billing', ?, ?)",
    ).bind(id).bind(&event).bind(detail).bind(now).execute(&mut *tx).await?;
    tx.commit().await?;
    Ok(())
}

fn fees(result: &Value) -> Option<(i64, i64, i64)> {
    let electric = result["electric_cents"].as_i64()?;
    let service = result["service_cents"].as_i64()?;
    let total = result["total_cents"].as_i64()?;
    (electric >= 0 && service >= 0 && total > 0 && electric.checked_add(service) == Some(total))
        .then_some((electric, service, total))
}
