//! 已支付订单授权查询。

use serde::Serialize;
use sqlx::{MySqlPool, Row};

#[derive(Serialize)]
pub(super) struct PendingOrder {
    pub id: u64,
    pub order_no: String,
}

/// 只扫描订单、支付意图和完整到账记录三方一致的待起充订单。
pub(super) async fn pending(
    pool: &MySqlPool,
    after: u64,
) -> Result<Vec<PendingOrder>, sqlx::Error> {
    sqlx::query(
        "SELECT c.id, c.order_no FROM charge_order c \
         JOIN charge_payment_intent i ON i.charge_order_id = c.id AND i.user_id = c.user_id AND i.status = 'paid' \
         JOIN payment_order p ON p.id = i.payment_order_id AND p.biz_type = 'charge' \
         AND p.biz_id = c.id AND p.user_id = c.user_id AND p.status = 'paid' \
         AND p.total_cents > 0 AND p.paid_cents >= p.total_cents \
         WHERE c.business_status = 'pending_start' AND c.deleted_at IS NULL AND c.id > ? ORDER BY c.id LIMIT 100",
    ).bind(after).try_map(|row: sqlx::mysql::MySqlRow| {
        Ok(PendingOrder { id: row.try_get("id")?, order_no: row.try_get("order_no")? })
    }).fetch_all(pool).await
}

#[derive(Serialize)]
pub(super) struct Paid {
    pub charge_order_id: u64,
    order_no: String,
    user_id: u64,
    device_id: String,
    port_no: u8,
    payment_order_id: u64,
    charge_mode: u8,
    charge_quantity: u16,
}

/// 核对订单和支付的归属、到账金额及冻结设备执行量。缺失或未付清返回空。
pub(super) async fn paid(pool: &MySqlPool, order_no: &str) -> Result<Option<Paid>, sqlx::Error> {
    sqlx::query(
        "SELECT c.id, c.order_no, c.user_id, c.device_id, c.port_no, p.id AS payment_order_id, c.charge_mode, c.charge_quantity \
         FROM charge_order c JOIN payment_order p ON p.id = c.payment_order_id \
         AND p.biz_type = 'charge' AND p.biz_id = c.id AND p.user_id = c.user_id AND p.status = 'paid' \
         WHERE c.order_no = ? AND c.business_status = 'pending_start' AND c.deleted_at IS NULL \
         AND p.paid_cents >= p.total_cents AND p.total_cents > 0 AND p.deleted_at IS NULL \
         AND ((c.charge_mode IN (0, 4) AND c.charge_quantity BETWEEN 1 AND 4320) \
         OR (c.charge_mode = 1 AND c.charge_quantity BETWEEN 1000 AND 65000)) LIMIT 1",
    ).bind(order_no).try_map(|row: sqlx::mysql::MySqlRow| {
        Ok(Paid {
            charge_order_id: row.try_get("id")?, order_no: row.try_get("order_no")?, user_id: row.try_get("user_id")?,
            device_id: row.try_get("device_id")?, port_no: row.try_get("port_no")?, payment_order_id: row.try_get("payment_order_id")?,
            charge_mode: row.try_get("charge_mode")?, charge_quantity: row.try_get("charge_quantity")?,
        })
    }).fetch_optional(pool).await
}

/// 冻结余额按分读取，缺少卡会话表示扫码订单。
pub(super) async fn card_snapshot(
    pool: &MySqlPool,
    order: u64,
) -> Result<Option<(String, i64)>, sqlx::Error> {
    sqlx::query_as("SELECT card_no, wallet_after_cents FROM card_charge WHERE charge_order_id = ?")
        .bind(order)
        .fetch_optional(pool)
        .await
}
