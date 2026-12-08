//! 启停回执共用订单和刷卡会话锁。

use sqlx::{MySql, Row, Transaction};
use time::PrimitiveDateTime;

pub(super) struct Order {
    pub user: u64,
    pub device: String,
    pub port: u8,
    pub payment: Option<u64>,
    pub business_status: String,
    pub started: Option<PrimitiveDateTime>,
}

/// 卡业务先锁会话。没有在线卡记录时按普通订单继续。
pub(super) async fn lock_card(
    tx: &mut Transaction<'_, MySql>,
    order: u64,
) -> Result<(), sqlx::Error> {
    let _: Option<u64> = sqlx::query_scalar(
        "SELECT charge_order_id FROM card_charge WHERE charge_order_id = ? FOR UPDATE",
    )
    .bind(order)
    .fetch_optional(&mut **tx)
    .await?;
    Ok(())
}

/// 锁定未删除订单，调用者须按各写入路径的顺序先锁前置资源。
pub(super) async fn lock_order(
    tx: &mut Transaction<'_, MySql>,
    id: u64,
    number: &str,
) -> Result<Option<Order>, sqlx::Error> {
    sqlx::query(
        "SELECT user_id, device_id, port_no, payment_order_id, CAST(business_status AS CHAR) AS business_status, started_at \
         FROM charge_order WHERE id = ? AND order_no = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    ).bind(id).bind(number).try_map(|row: sqlx::mysql::MySqlRow| {
        Ok(Order { user: row.try_get("user_id")?, device: row.try_get("device_id")?, port: row.try_get("port_no")?,
            payment: row.try_get("payment_order_id")?, business_status: row.try_get("business_status")?, started: row.try_get("started_at")? })
    }).fetch_optional(&mut **tx).await
}
