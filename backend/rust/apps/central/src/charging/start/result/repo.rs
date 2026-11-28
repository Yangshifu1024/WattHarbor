//! 启动回执、订单状态、余额退款和 Outbox 同事务提交。

use serde_json::json;
use sha2::{Digest, Sha256};
use sqlx::{MySql, MySqlPool, Row, Transaction, mysql::MySqlQueryResult};
use time::PrimitiveDateTime;

use super::StartResult;
use crate::{outbox, wallet};

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("启动回执与订单或已有记录冲突")]
    Conflict,
    #[error("启动回执写入数据库失败")]
    Storage(#[from] sqlx::Error),
    #[error("启动回执编码失败")]
    Json(#[from] serde_json::Error),
    #[error("启动拒绝的钱包退款失败")]
    Wallet(#[from] wallet::Error),
}

struct Order {
    user: u64,
    device: String,
    port: u8,
    payment: Option<u64>,
    status: String,
}

struct Payment {
    id: u64,
    user: u64,
    method: String,
}

type Receipt = (
    u64,
    Option<String>,
    Option<String>,
    Option<u8>,
    Option<u64>,
    bool,
    Option<u8>,
    Option<PrimitiveDateTime>,
);

/// 与 Go 使用 READ COMMITTED，按钱包、卡会话、订单、支付次序取得锁。
/// 精确重放返回 true，内容不一致或端口已占用时整事务回滚。
pub(crate) async fn apply(pool: &MySqlPool, result: &StartResult) -> Result<bool, Error> {
    let mut tx = pool
        .begin_with("SET TRANSACTION ISOLATION LEVEL READ COMMITTED; START TRANSACTION")
        .await?;
    let payment = payment(&mut tx, result.charge_order_id).await?;
    let mut wallet = if payment.method == "balance" {
        Some(wallet::lock(&mut tx, payment.user).await?)
    } else {
        None
    };
    let _: Option<u64> = sqlx::query_scalar(
        "SELECT charge_order_id FROM card_charge WHERE charge_order_id = ? FOR UPDATE",
    )
    .bind(result.charge_order_id)
    .fetch_optional(&mut *tx)
    .await?;
    let order = lock_order(&mut tx, result).await?;
    if order.device != result.device_id
        || order.port != result.port_no
        || order.user != payment.user
        || order.payment != Some(payment.id)
    {
        return Err(Error::Conflict);
    }
    let received = PrimitiveDateTime::new(result.occurred_at.date(), result.occurred_at.time());
    let receipt: Option<Receipt> = sqlx::query_as(
        "SELECT charge_order_id, order_no, device_id, port_no, port_id, success, result_code, occurred_at \
         FROM charge_start_receipt WHERE command_id = ? LIMIT 1",
    ).bind(&result.command_id).fetch_optional(&mut *tx).await?;
    if let Some((id, number, device, port, port_id, success, code, at)) = receipt {
        if id != result.charge_order_id
            || number.as_deref() != Some(result.order_no.as_str())
            || device.as_deref() != Some(result.device_id.as_str())
            || port != Some(result.port_no)
            || port_id != Some(result.port_id)
            || success != result.success
            || code != Some(result.result_code)
            || at != Some(received)
        {
            return Err(Error::Conflict);
        }
        tx.commit().await?;
        return Ok(true);
    }
    if order.status != "paid" {
        return Err(Error::Conflict);
    }

    unique(sqlx::query(
        "INSERT INTO charge_start_receipt (charge_order_id, command_id, order_no, device_id, port_no, port_id, success, result_code, occurred_at) \
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
    ).bind(result.charge_order_id).bind(&result.command_id).bind(&result.order_no).bind(&result.device_id)
        .bind(result.port_no).bind(result.port_id).bind(result.success).bind(result.result_code)
        .bind(received).execute(&mut *tx).await)?;
    let (event, stream) = if result.success {
        accept(&mut tx, result, &order, received).await?;
        ("start_acked", "charge_started_stream")
    } else {
        reject(&mut tx, result, &payment, wallet.as_mut(), received).await?;
        ("start_rejected", "charge_start_rejected_stream")
    };
    sqlx::query(
        "INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at) \
         VALUES (?, ?, ?, 'gateway', ?, ?)",
    ).bind(result.charge_order_id).bind(&result.command_id).bind(event)
        .bind(format!("device={} port={} result={}", result.device_id, result.port_no, result.result_code))
        .bind(received).execute(&mut *tx).await?;
    outbox::append(
        &mut tx,
        &result.command_id,
        stream,
        serde_json::to_value(result)?,
    )
    .await?;
    tx.commit().await?;
    Ok(false)
}

async fn payment(tx: &mut Transaction<'_, MySql>, order: u64) -> Result<Payment, Error> {
    let source: Option<(u64, u64, String)> = sqlx::query_as(
        "SELECT p.id, p.user_id, CAST(p.pay_method AS CHAR) FROM payment_order p \
         JOIN charge_order c ON c.payment_order_id = p.id AND c.id = ? \
         WHERE p.biz_type = 'charge' AND p.biz_id = c.id AND p.user_id = c.user_id AND p.deleted_at IS NULL LIMIT 1",
    ).bind(order).fetch_optional(&mut **tx).await?;
    let (id, user, method) = source.ok_or(Error::Conflict)?;
    Ok(Payment { id, user, method })
}

async fn lock_order(tx: &mut Transaction<'_, MySql>, result: &StartResult) -> Result<Order, Error> {
    sqlx::query(
        "SELECT user_id, device_id, port_no, payment_order_id, CAST(status AS CHAR) AS status FROM charge_order \
         WHERE id = ? AND order_no = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    ).bind(result.charge_order_id).bind(&result.order_no).try_map(|row: sqlx::mysql::MySqlRow| {
        Ok(Order { user: row.try_get("user_id")?, device: row.try_get("device_id")?, port: row.try_get("port_no")?,
            payment: row.try_get("payment_order_id")?, status: row.try_get("status")? })
    }).fetch_optional(&mut **tx).await?.ok_or(Error::Conflict)
}

async fn accept(
    tx: &mut Transaction<'_, MySql>,
    result: &StartResult,
    order: &Order,
    received: PrimitiveDateTime,
) -> Result<(), Error> {
    sqlx::query(
        "UPDATE card_operation SET status = 'confirmed', confirmed_at = ? \
         WHERE charge_order_id = ? AND kind = 'start' AND status = 'confirming'",
    )
    .bind(received)
    .bind(result.charge_order_id)
    .execute(&mut **tx)
    .await?;
    unique(sqlx::query(
        "INSERT INTO active_port_charge (port_id, device_id, port_no, charge_order_id, user_id, started_at) VALUES (?, ?, ?, ?, ?, ?)",
    ).bind(result.port_id).bind(&result.device_id).bind(result.port_no).bind(result.charge_order_id)
        .bind(order.user).bind(received).execute(&mut **tx).await)?;
    let transitioned = sqlx::query(
        "UPDATE charge_order SET status = 'charging', started_at = ? \
         WHERE id = ? AND order_no = ? AND status = 'paid' AND deleted_at IS NULL",
    )
    .bind(received)
    .bind(result.charge_order_id)
    .bind(&result.order_no)
    .execute(&mut **tx)
    .await?;
    exact_transition(transitioned)
}

async fn reject(
    tx: &mut Transaction<'_, MySql>,
    result: &StartResult,
    payment: &Payment,
    wallet: Option<&mut wallet::LockedWallet>,
    received: PrimitiveDateTime,
) -> Result<(), Error> {
    let reason = format!("device START rejected: {}", result.result_code);
    let transitioned = sqlx::query(
        "UPDATE charge_order SET status = 'refunding', failure_reason = ? \
         WHERE id = ? AND order_no = ? AND status = 'paid' AND deleted_at IS NULL",
    )
    .bind(&reason)
    .bind(result.charge_order_id)
    .bind(&result.order_no)
    .execute(&mut **tx)
    .await?;
    exact_transition(transitioned)?;

    let amounts: Option<(i64, i64, i64, Option<String>, String)> = sqlx::query_as(
        "SELECT total_cents, paid_cents, refunded_cents, wechat_transaction_id, CAST(status AS CHAR) FROM payment_order \
         WHERE id = ? AND biz_type = 'charge' AND biz_id = ? AND user_id = ? AND pay_method = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    ).bind(payment.id).bind(result.charge_order_id).bind(payment.user).bind(&payment.method)
        .fetch_optional(&mut **tx).await?;
    let (total, paid, refunded, channel_transaction, status) = amounts.ok_or(Error::Conflict)?;
    if refunded < 0 || refunded > paid || paid > total {
        return Err(Error::Conflict);
    }
    let remaining = paid
        .checked_sub(refunded)
        .filter(|cents| *cents >= 0)
        .ok_or(Error::Conflict)?;
    if let Some(wallet) = wallet {
        if remaining > 0 {
            let refund = format!("CSF{}", result.command_id);
            wallet.refund(tx, remaining, &refund, &reason).await?;
            let refunded_payment = sqlx::query(
                "UPDATE payment_order SET refunded_cents = ?, status = 'refunded' \
                 WHERE id = ? AND biz_type = 'charge' AND biz_id = ? AND user_id = ? AND pay_method = 'balance' AND deleted_at IS NULL",
            )
            .bind(paid)
            .bind(payment.id)
            .bind(result.charge_order_id)
            .bind(payment.user)
            .execute(&mut **tx)
            .await?;
            exact_transition(refunded_payment)?;
            sqlx::query("UPDATE charge_order SET payment_status = 'refunded' WHERE payment_order_id = ? AND user_id = ?")
                .bind(payment.id).bind(payment.user).execute(&mut **tx).await?;
            add_refund(
                tx,
                payment,
                result.charge_order_id,
                &refund,
                remaining,
                &reason,
                "success",
            )
            .await?;
        }
        sqlx::query("UPDATE charge_order SET status = 'refunded' WHERE id = ? AND order_no = ? AND status = 'refunding'")
            .bind(result.charge_order_id).bind(&result.order_no).execute(&mut **tx).await?;
        sqlx::query(
            "UPDATE card_operation SET status = 'failed', failure_reason = ?, confirmed_at = ? \
             WHERE charge_order_id = ? AND kind = 'start'",
        )
        .bind(&reason)
        .bind(received)
        .bind(result.charge_order_id)
        .execute(&mut **tx)
        .await?;
        sqlx::query("UPDATE card_charge SET active_port = NULL WHERE charge_order_id = ?")
            .bind(result.charge_order_id)
            .execute(&mut **tx)
            .await?;
    } else {
        if payment.method != "wechat"
            || status != "paid"
            || remaining <= 0
            || total <= 0
            || paid > total - refunded
            || channel_transaction.as_ref().is_none_or(String::is_empty)
        {
            return Err(Error::Conflict);
        }
        let mut hash = Sha256::new();
        hash.update(b"start-failure\0");
        hash.update(result.command_id.as_bytes());
        let suffix = hex::encode(&hash.finalize()[..16]);
        let refund = format!("RF{suffix}");
        let event = format!("R{suffix}");
        add_refund(
            tx,
            payment,
            result.charge_order_id,
            &refund,
            remaining,
            &reason,
            "pending",
        )
        .await?;
        outbox::append(tx, &event, "refund_required_stream", json!({
            "event_id": &event, "refund_no": refund, "payment_order_id": payment.id,
            "charge_order_id": result.charge_order_id, "order_no": result.order_no, "amount_cents": remaining,
        })).await?;
    }
    Ok(())
}

async fn add_refund(
    tx: &mut Transaction<'_, MySql>,
    payment: &Payment,
    order: u64,
    refund: &str,
    cents: i64,
    reason: &str,
    status: &str,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents, reason, status, execution_policy, created_month) \
         VALUES (?, ?, ?, 'charge', ?, ?, ?, ?, 'automatic', UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    ).bind(refund).bind(payment.id).bind(payment.user).bind(order).bind(cents).bind(reason).bind(status)
        .execute(&mut **tx).await?;
    Ok(())
}

fn unique(query: Result<MySqlQueryResult, sqlx::Error>) -> Result<(), Error> {
    match query {
        Ok(_) => Ok(()),
        Err(sqlx::Error::Database(error)) if error.is_unique_violation() => Err(Error::Conflict),
        Err(error) => Err(error.into()),
    }
}

fn exact_transition(updated: MySqlQueryResult) -> Result<(), Error> {
    if updated.rows_affected() != 1 {
        return Err(Error::Conflict);
    }
    Ok(())
}
