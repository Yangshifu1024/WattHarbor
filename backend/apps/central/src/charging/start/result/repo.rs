//! 启动回执、订单状态、余额退款和 Outbox 同事务提交。

use backend_infra::mysql::begin_read_committed;
use serde_json::json;
use sha2::{Digest, Sha256};
use sqlx::{MySql, MySqlPool, Transaction, mysql::MySqlQueryResult};
use time::PrimitiveDateTime;

use super::StartResult;
use crate::{
    charging::{
        funding,
        lifecycle::{self, Order},
    },
    outbox, wallet,
};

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
    let mut tx = begin_read_committed(pool).await?;
    let payment = payment(&mut tx, result.charge_order_id).await?;
    let mut wallet = if payment.method == "balance" {
        Some(wallet::lock(&mut tx, payment.user).await?)
    } else {
        None
    };
    lifecycle::lock_card(&mut tx, result.charge_order_id).await?;
    let order = lifecycle::lock_order(&mut tx, result.charge_order_id, &result.order_no)
        .await?
        .ok_or(Error::Conflict)?;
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
    if order.business_status != "pending_start" {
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
        "UPDATE charge_order SET business_status = 'charging', started_at = ? \
         WHERE id = ? AND order_no = ? AND business_status = 'pending_start' AND deleted_at IS NULL",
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
    // 设备拒绝启动即锁定业务终态为 failed；资金退回只更新支付状态与退款记录，不再回写业务状态。
    let transitioned = sqlx::query(
        "UPDATE charge_order SET business_status = 'failed', failure_reason = ? \
         WHERE id = ? AND order_no = ? AND business_status = 'pending_start' AND deleted_at IS NULL",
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
    // 启动失败退回全部实付现金时，券尚未形成消费，退回未使用并清掉订单折扣。部分退款不退券。
    if refunded == 0 && remaining == paid && paid > 0 {
        let restored =
            crate::payments::restore_full_refund(tx, payment.id, payment.user, &result.order_no)
                .await
                .map_err(|error| match error {
                    crate::payments::RestoreError::Conflict => Error::Conflict,
                    crate::payments::RestoreError::Storage(cause) => Error::Storage(cause),
                })?;
        if restored {
            sqlx::query("UPDATE charge_order SET discount_cents = 0 WHERE id = ? AND order_no = ?")
                .bind(result.charge_order_id)
                .bind(&result.order_no)
                .execute(&mut **tx)
                .await?;
        }
    }
    if let Some(wallet) = wallet {
        if remaining > 0 {
            let refund = format!("CSF{}", result.command_id);
            wallet.refund(tx, remaining, &refund, &reason).await?;
            if !funding::confirm_balance_refund(
                tx,
                payment.id,
                payment.user,
                result.charge_order_id,
                paid,
                paid,
            )
            .await?
            {
                return Err(Error::Conflict);
            }
            funding::record(
                tx,
                funding::Refund {
                    number: &refund,
                    payment: payment.id,
                    user: payment.user,
                    order: result.charge_order_id,
                    cents: remaining,
                    reason: &reason,
                    status: "success",
                },
            )
            .await?;
        }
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
        funding::record(
            tx,
            funding::Refund {
                number: &refund,
                payment: payment.id,
                user: payment.user,
                order: result.charge_order_id,
                cents: remaining,
                reason: &reason,
                status: "pending",
            },
        )
        .await?;
        outbox::append(tx, &event, "refund_required_stream", json!({
            "event_id": &event, "refund_no": refund, "payment_order_id": payment.id,
            "charge_order_id": result.charge_order_id, "order_no": result.order_no, "amount_cents": remaining,
        })).await?;
    }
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

#[cfg(test)]
mod tests {
    use super::{Payment, StartResult, reject};
    use crate::wallet;
    use time::{OffsetDateTime, PrimitiveDateTime};

    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn start_rejection_sets_business_failed_independently_of_payment_refund()
    -> anyhow::Result<()> {
        let db = crate::test_db::single_connection().await?;
        let mut tx = db.begin().await?;
        let now = OffsetDateTime::now_utc();
        let received = PrimitiveDateTime::new(now.date(), now.time());

        // 1. 余额启动失败：business_status=failed，同时即时退回钱包且 payment_status=refunded
        let user_bal = sqlx::query("INSERT INTO user (openid) VALUES ('test-reject-balance')")
            .execute(&mut *tx)
            .await?
            .last_insert_id();
        sqlx::query("INSERT INTO wallet_account (user_id, balance_cents) VALUES (?, 500)")
            .bind(user_bal)
            .execute(&mut *tx)
            .await?;
        let order_bal = sqlx::query(
            "INSERT INTO charge_order (order_no, user_id, device_id, port_no, business_status, payment_status, created_month) \
             VALUES ('C-REJECT-BAL', ?, 'DEV-REJ', 1, 'pending_start', 'paid', '2026-12-01')",
        )
        .bind(user_bal)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        let payment_bal = sqlx::query(
            "INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, paid_cents, status, created_month) \
             VALUES ('P-REJECT-BAL', 'charge', ?, ?, 'balance', 200, 200, 'paid', '2026-12-01')",
        )
        .bind(order_bal)
        .bind(user_bal)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        sqlx::query("UPDATE charge_order SET payment_order_id = ? WHERE id = ?")
            .bind(payment_bal)
            .bind(order_bal)
            .execute(&mut *tx)
            .await?;

        let mut locked_wallet = wallet::lock(&mut tx, user_bal).await?;
        let bal_res = StartResult {
            command_id: "00000000-0000-4000-8000-000000000001".into(),
            charge_order_id: order_bal,
            order_no: "C-REJECT-BAL".into(),
            device_id: "DEV-REJ".into(),
            port_no: 1,
            port_id: 1,
            success: false,
            result_code: 2,
            occurred_at: now,
        };
        reject(
            &mut tx,
            &bal_res,
            &Payment {
                id: payment_bal,
                user: user_bal,
                method: "balance".into(),
            },
            Some(&mut locked_wallet),
            received,
        )
        .await?;
        let (biz, pay): (String, String) = sqlx::query_as(
            "SELECT CAST(business_status AS CHAR), CAST(payment_status AS CHAR) FROM charge_order WHERE id = ?",
        )
        .bind(order_bal)
        .fetch_one(&mut *tx)
        .await?;
        let balance: i64 =
            sqlx::query_scalar("SELECT balance_cents FROM wallet_account WHERE user_id = ?")
                .bind(user_bal)
                .fetch_one(&mut *tx)
                .await?;
        assert_eq!(biz, "failed");
        assert_eq!(pay, "refunded");
        assert_eq!(balance, 700);

        // 2. 微信启动失败：business_status=failed，渠道退款待执行期间 payment_status 保持 paid 且落 pending refund_record
        let user_wx = sqlx::query("INSERT INTO user (openid) VALUES ('test-reject-wechat')")
            .execute(&mut *tx)
            .await?
            .last_insert_id();
        let order_wx = sqlx::query(
            "INSERT INTO charge_order (order_no, user_id, device_id, port_no, business_status, payment_status, created_month) \
             VALUES ('C-REJECT-WX', ?, 'DEV-REJ', 2, 'pending_start', 'paid', '2026-12-01')",
        )
        .bind(user_wx)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        let payment_wx = sqlx::query(
            "INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, paid_cents, wechat_transaction_id, status, created_month) \
             VALUES ('P-REJECT-WX', 'charge', ?, ?, 'wechat', 300, 300, 'WX-REJ-1', 'paid', '2026-12-01')",
        )
        .bind(order_wx)
        .bind(user_wx)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        sqlx::query("UPDATE charge_order SET payment_order_id = ? WHERE id = ?")
            .bind(payment_wx)
            .bind(order_wx)
            .execute(&mut *tx)
            .await?;

        let wx_res = StartResult {
            command_id: "00000000-0000-4000-8000-000000000002".into(),
            charge_order_id: order_wx,
            order_no: "C-REJECT-WX".into(),
            device_id: "DEV-REJ".into(),
            port_no: 2,
            port_id: 2,
            success: false,
            result_code: 3,
            occurred_at: now,
        };
        reject(
            &mut tx,
            &wx_res,
            &Payment {
                id: payment_wx,
                user: user_wx,
                method: "wechat".into(),
            },
            None,
            received,
        )
        .await?;
        let (biz_wx, pay_wx): (String, String) = sqlx::query_as(
            "SELECT CAST(business_status AS CHAR), CAST(payment_status AS CHAR) FROM charge_order WHERE id = ?",
        )
        .bind(order_wx)
        .fetch_one(&mut *tx)
        .await?;
        let pending_refunds: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM refund_record WHERE payment_order_id = ? AND status = 'pending'",
        )
        .bind(payment_wx)
        .fetch_one(&mut *tx)
        .await?;
        assert_eq!(biz_wx, "failed");
        assert_eq!(pay_wx, "paid");
        assert_eq!(pending_refunds, 1);

        tx.rollback().await?;
        Ok(())
    }
}
