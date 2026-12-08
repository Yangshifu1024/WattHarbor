//! 保存首次刷卡的余额支付、待起充订单和冻结套餐。

use sqlx::{MySql, Transaction, types::Json};

use super::{Error, Operation, repo::unique};
use crate::{charging::pricing::CardQuote, discovery::Port, payments, snowflake};

pub(super) struct Purchase<'a> {
    pub port: &'a Port,
    pub station: u64,
    pub user: u64,
    pub card_no: &'a str,
    pub quote: &'a CardQuote,
    pub operation: &'a Operation,
    pub wallet_after: i64,
}

pub(super) async fn insert(
    tx: &mut Transaction<'_, MySql>,
    input: Purchase<'_>,
) -> Result<u64, Error> {
    let Purchase {
        port,
        station,
        user,
        card_no,
        quote,
        operation,
        wallet_after,
    } = input;
    let merchant = format!("P{}", snowflake::next(tx).await?);
    if payments::occupied_port(tx, &port.port_id).await? {
        return Err(Error::Declined(false));
    }
    let number =
        payments::charge_number(&port.device_id, port.port_no).ok_or(Error::Declined(false))?;
    let exists: bool =
        sqlx::query_scalar("SELECT EXISTS (SELECT 1 FROM charge_order WHERE order_no = ?)")
            .bind(&number)
            .fetch_one(&mut **tx)
            .await?;
    if exists {
        return Err(Error::Declined(false));
    }
    let payment = sqlx::query(
        "INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents,
         paid_cents, status, paid_at, created_month) VALUES (?, 'charge', 0, ?, 'balance', ?, ?, 'paid',
         UTC_TIMESTAMP(3), UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    )
    .bind(&merchant)
    .bind(user)
    .bind(operation.price_cents)
    .bind(operation.price_cents)
    .execute(&mut **tx)
    .await?
    .last_insert_id();
    let order = unique(sqlx::query(
        "INSERT INTO charge_order (order_no, user_id, device_id, port_no, port_code, payment_order_id,
         business_status, payment_status, charge_mode, charge_quantity, created_month)
         VALUES (?, ?, ?, ?, ?, ?, 'pending_start', 'paid', 4, ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    )
    .bind(&number)
    .bind(user)
    .bind(&port.device_id)
    .bind(port.port_no)
    .bind(&port.port_id)
    .bind(payment)
    .bind(quote.max_minutes)
    .execute(&mut **tx)
    .await)?
    .last_insert_id();
    if order == 0 || order > i64::MAX as u64 {
        return Err(Error::Declined(false));
    }
    sqlx::query("UPDATE payment_order SET biz_id = ? WHERE id = ?")
        .bind(order)
        .bind(payment)
        .execute(&mut **tx)
        .await?;

    let intent = uuid::Uuid::new_v4().to_string();
    unique(sqlx::query(
        "INSERT INTO charge_payment_intent (intent_id, client_request_id, merchant_order_no,
         payment_order_id, user_id, openid, device_id, port_no, port_code, station_id,
         pricing_rule_id, pricing_rule_version, pricing_snapshot, estimated_kwh, estimated_minutes,
         electric_cents, service_cents, total_cents, charge_mode, charge_quantity, status, expires_at,
         charge_order_id, coupon_grant_id)
         VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, 0.000, ?, 0, 0, ?, 4, ?, 'paid',
         UTC_TIMESTAMP(3) + INTERVAL 5 MINUTE, ?, 0)",
    )
    .bind(&intent)
    .bind(&operation.operation_id)
    .bind(&merchant)
    .bind(payment)
    .bind(user)
    .bind(&port.device_id)
    .bind(port.port_no)
    .bind(&port.port_id)
    .bind(station)
    .bind(quote.rule_id)
    .bind(quote.version)
    .bind(Json(&quote.snapshot))
    .bind(operation.minutes)
    .bind(operation.price_cents)
    .bind(quote.max_minutes)
    .bind(order)
    .execute(&mut **tx)
    .await)?;
    sqlx::query(
        "INSERT INTO charge_order_pricing (charge_order_id, payment_intent_id, user_id, port_code, pricing_snapshot)
         VALUES (?, ?, ?, ?, ?)",
    )
    .bind(order)
    .bind(&intent)
    .bind(user)
    .bind(&port.port_id)
    .bind(Json(&quote.snapshot))
    .execute(&mut **tx)
    .await?;
    unique(
        sqlx::query(
            "INSERT INTO card_charge (charge_order_id, card_id, port_code, active_port, paid_cents,
         purchased_minutes, max_minutes, card_no, wallet_after_cents, package_json)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
        )
        .bind(order)
        .bind(operation.card_id)
        .bind(&port.port_id)
        .bind(&port.port_id)
        .bind(operation.price_cents)
        .bind(operation.minutes)
        .bind(quote.max_minutes)
        .bind(card_no)
        .bind(wallet_after)
        .bind(Json(&quote.package))
        .execute(&mut **tx)
        .await,
    )?;
    Ok(order)
}
