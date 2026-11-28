//! 支付与退款账本的共同事务写入。

use sqlx::{MySql, Transaction};

pub(crate) struct Refund<'a> {
    pub number: &'a str,
    pub payment: u64,
    pub user: u64,
    pub order: u64,
    pub cents: i64,
    pub reason: &'a str,
    pub status: &'a str,
}

/// 调用方持有支付行锁。退款记录沿用原支付和订单归属及 UTC 月分区。
pub(crate) async fn record(
    tx: &mut Transaction<'_, MySql>,
    refund: Refund<'_>,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "INSERT INTO refund_record (refund_no, payment_order_id, user_id, biz_type, biz_id, refund_cents, reason, status, execution_policy, created_month) \
         VALUES (?, ?, ?, 'charge', ?, ?, ?, ?, 'automatic', UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    ).bind(refund.number).bind(refund.payment).bind(refund.user).bind(refund.order)
        .bind(refund.cents).bind(refund.reason).bind(refund.status).execute(&mut **tx).await?;
    Ok(())
}

/// 钱包账本已写入后，同步已成功退款金额及支付和订单的展示状态。
pub(crate) async fn confirm_balance_refund(
    tx: &mut Transaction<'_, MySql>,
    id: u64,
    user: u64,
    order: u64,
    refunded: i64,
    paid: i64,
) -> Result<bool, sqlx::Error> {
    let status = if refunded == paid {
        "refunded"
    } else {
        "partial_refunded"
    };
    let updated = sqlx::query(
        "UPDATE payment_order SET refunded_cents = ?, status = ? \
         WHERE id = ? AND biz_type = 'charge' AND biz_id = ? AND user_id = ? AND pay_method = 'balance' AND deleted_at IS NULL",
    ).bind(refunded).bind(status).bind(id).bind(order).bind(user).execute(&mut **tx).await?;
    if updated.rows_affected() != 1 {
        return Ok(false);
    }
    sqlx::query(
        "UPDATE charge_order SET payment_status = ? WHERE payment_order_id = ? AND user_id = ?",
    )
    .bind(status)
    .bind(id)
    .bind(user)
    .execute(&mut **tx)
    .await?;
    Ok(true)
}
