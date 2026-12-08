//! 刷卡事务串行化卡、钱包、会话、订单与支付，精确重放沿用原操作。

use backend_infra::mysql::begin_read_committed;
use sqlx::{MySql, MySqlPool, Row, Transaction, mysql::MySqlRow, types::Json};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};
use uuid::Uuid;

use super::{Error, Operation, Swipe, start};
use crate::{
    charging::pricing::{CardQuote, Package},
    discovery::Port,
    wallet::{self, LockedWallet},
};

struct Session {
    order: u64,
    card: u64,
    purchased: u16,
    maximum: u16,
    package: Package,
}

pub(super) async fn replay(
    db: &MySqlPool,
    input: &Swipe,
) -> Result<Option<Operation>, sqlx::Error> {
    sqlx::query(
        "SELECT o.operation_id, o.device_id, o.event_id, o.charge_order_id, o.card_id,
         CAST(o.kind AS CHAR) AS kind, o.price_cents, o.minutes, CAST(o.status AS CHAR) AS status
         FROM card_operation o JOIN online_card c ON c.id = o.card_id
         JOIN card_charge s ON s.charge_order_id = o.charge_order_id
         WHERE o.event_id = ? AND c.card_no = ? AND s.port_code = ? LIMIT 1",
    )
    .bind(&input.event_id)
    .bind(&input.card_no)
    .bind(&input.port_id)
    .try_map(read_operation)
    .fetch_optional(db)
    .await
}

pub(super) async fn apply(
    db: &MySqlPool,
    input: &Swipe,
    port: &Port,
    station: u64,
    quote: Option<CardQuote>,
) -> Result<Operation, Error> {
    if !super::super::valid_number(&input.card_no) || input.card_no.parse::<u32>().is_err() {
        return Err(Error::Declined(false));
    }
    let mut tx = begin_read_committed(db).await?;
    let (card, user, status): (u64, u64, String) = sqlx::query_as(
        "SELECT id, user_id, CAST(status AS CHAR) FROM online_card WHERE card_no = ? FOR UPDATE",
    )
    .bind(&input.card_no)
    .fetch_one(&mut *tx)
    .await?;
    if let Some((previous, original_port)) =
        existing(&mut tx, &port.device_id, &input.event_id).await?
    {
        if previous.card_id != card || original_port.as_deref() != Some(port.port_id.as_str()) {
            return Err(Error::Declined(false));
        }
        tx.commit().await?;
        return Ok(previous);
    }
    if status != "active" {
        return Err(Error::Declined(false));
    }
    sqlx::query_scalar::<_, u64>(
        "SELECT id FROM user WHERE id = ? AND status = 'active' AND deleted_at IS NULL",
    )
    .bind(user)
    .fetch_one(&mut *tx)
    .await?;
    let mut wallet = wallet::lock(&mut tx, user).await?;
    let mut operation = Operation {
        operation_id: Uuid::new_v4().to_string(),
        device_id: port.device_id.clone(),
        event_id: input.event_id.clone(),
        charge_order_id: 0,
        card_id: card,
        kind: "start".into(),
        price_cents: 0,
        minutes: 0,
        status: "confirming".into(),
    };
    if let Some(session) = locked_session(&mut tx, &port.port_id).await? {
        operation.kind = "extend".into();
        operation.status = "confirmed".into();
        operation.charge_order_id = session.order;
        (operation.minutes, operation.price_cents) =
            extend(&mut tx, session, card, user, &wallet).await?;
    } else {
        let quote = quote
            .filter(|_| port.available)
            .ok_or(Error::Declined(false))?;
        (operation.minutes, operation.price_cents) =
            purchase(&wallet, &quote.package, 0, quote.max_minutes)?;
        operation.charge_order_id = start::insert(
            &mut tx,
            start::Purchase {
                port,
                station,
                user,
                card_no: &input.card_no,
                quote: &quote,
                operation: &operation,
                wallet_after: wallet.available() - operation.price_cents,
            },
        )
        .await?;
    }
    wallet
        .debit_card(
            &mut tx,
            operation.price_cents,
            &format!("CP{}", operation.operation_id),
            &format!("在线刷卡{}", operation.kind),
        )
        .await?;
    record(&mut tx, &operation).await?;
    tx.commit().await?;
    Ok(operation)
}

async fn existing(
    tx: &mut Transaction<'_, MySql>,
    device: &str,
    event: &str,
) -> Result<Option<(Operation, Option<String>)>, sqlx::Error> {
    sqlx::query(
        "SELECT o.operation_id, o.device_id, o.event_id, o.charge_order_id, o.card_id,
         CAST(o.kind AS CHAR) AS kind, o.price_cents, o.minutes, CAST(o.status AS CHAR) AS status, s.port_code
         FROM card_operation o LEFT JOIN card_charge s ON s.charge_order_id = o.charge_order_id
         WHERE o.device_id = ? AND o.event_id = ?",
    )
    .bind(device)
    .bind(event)
    .try_map(|row: MySqlRow| {
        let port = row.try_get("port_code")?;
        Ok((read_operation(row)?, port))
    })
    .fetch_optional(&mut **tx)
    .await
}

fn read_operation(row: MySqlRow) -> Result<Operation, sqlx::Error> {
    Ok(Operation {
        operation_id: row.try_get("operation_id")?,
        device_id: row.try_get("device_id")?,
        event_id: row.try_get("event_id")?,
        charge_order_id: row.try_get("charge_order_id")?,
        card_id: row.try_get("card_id")?,
        kind: row.try_get("kind")?,
        price_cents: row.try_get("price_cents")?,
        minutes: row.try_get("minutes")?,
        status: row.try_get("status")?,
    })
}

async fn locked_session(
    tx: &mut Transaction<'_, MySql>,
    port: &str,
) -> Result<Option<Session>, Error> {
    let row: Option<(u64, u64, u16, u16, Json<serde_json::Value>)> = sqlx::query_as(
        "SELECT charge_order_id, card_id, purchased_minutes, max_minutes, package_json
         FROM card_charge WHERE active_port = ? FOR UPDATE",
    )
    .bind(port)
    .fetch_optional(&mut **tx)
    .await?;
    row.map(|(order, card, purchased, maximum, Json(raw))| {
        Ok(Session {
            order,
            card,
            purchased,
            maximum,
            package: serde_json::from_value(raw).map_err(|_| Error::Declined(false))?,
        })
    })
    .transpose()
}

fn purchase(
    wallet: &LockedWallet,
    package: &Package,
    purchased: u16,
    maximum: u16,
) -> Result<(u16, i64), Error> {
    let (minutes, cents) = package
        .card_duration()
        .filter(|(minutes, _)| u32::from(purchased) + u32::from(*minutes) <= u32::from(maximum))
        .ok_or(Error::Declined(false))?;
    if wallet.available() < cents {
        return Err(Error::Declined(true));
    }
    if !wallet.active() {
        return Err(Error::Declined(false));
    }
    Ok((minutes, cents))
}

async fn extend(
    tx: &mut Transaction<'_, MySql>,
    session: Session,
    card: u64,
    user: u64,
    wallet: &LockedWallet,
) -> Result<(u16, i64), Error> {
    if session.card != card {
        return Err(Error::Declined(false));
    }
    let (payment, started): (u64, PrimitiveDateTime) = sqlx::query_as(
        "SELECT payment_order_id, started_at FROM charge_order
         WHERE id = ? AND user_id = ? AND business_status = 'charging' AND deleted_at IS NULL
         AND payment_order_id IS NOT NULL AND started_at IS NOT NULL LIMIT 1 FOR UPDATE",
    )
    .bind(session.order)
    .bind(user)
    .fetch_one(&mut **tx)
    .await?;
    if OffsetDateTime::now_utc()
        >= started.assume_utc() + Duration::minutes(i64::from(session.purchased))
    {
        return Err(Error::Declined(false));
    }
    let blocked: bool = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM charge_billing_cutoff WHERE charge_order_id = ?)
         OR EXISTS (SELECT 1 FROM card_operation WHERE charge_order_id = ? AND status = 'confirming')",
    )
    .bind(session.order)
    .bind(session.order)
    .fetch_one(&mut **tx)
    .await?;
    if blocked {
        return Err(Error::Declined(false));
    }
    let (minutes, cents) = purchase(wallet, &session.package, session.purchased, session.maximum)?;
    let updated = sqlx::query(
        "UPDATE payment_order SET total_cents = total_cents + ?, paid_cents = paid_cents + ?
         WHERE id = ? AND user_id = ? AND biz_type = 'charge' AND biz_id = ? AND pay_method = 'balance'
         AND status IN ('paid','partial_refunded') AND deleted_at IS NULL",
    )
    .bind(cents)
    .bind(cents)
    .bind(payment)
    .bind(user)
    .bind(session.order)
    .execute(&mut **tx)
    .await?;
    if updated.rows_affected() != 1 {
        return Err(Error::Declined(false));
    }
    sqlx::query(
        "UPDATE charge_order c JOIN payment_order p ON p.id = c.payment_order_id
         SET c.payment_status = CASE WHEN p.refunded_cents >= p.paid_cents THEN 'refunded'
                                     WHEN p.refunded_cents > 0 THEN 'partial_refunded' ELSE 'paid' END
         WHERE c.id = ?",
    ).bind(session.order).execute(&mut **tx).await?;
    sqlx::query(
        "UPDATE card_charge SET paid_cents = paid_cents + ?, purchased_minutes = purchased_minutes + ?
         WHERE charge_order_id = ?",
    ).bind(cents).bind(minutes).bind(session.order).execute(&mut **tx).await?;
    Ok((minutes, cents))
}

async fn record(tx: &mut Transaction<'_, MySql>, operation: &Operation) -> Result<(), Error> {
    let persisted = sqlx::query(
        "INSERT INTO card_operation (operation_id, device_id, event_id, charge_order_id, card_id,
         kind, price_cents, minutes, status, confirmed_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, IF(? = 'extend', UTC_TIMESTAMP(3), NULL))",
    )
    .bind(&operation.operation_id)
    .bind(&operation.device_id)
    .bind(&operation.event_id)
    .bind(operation.charge_order_id)
    .bind(operation.card_id)
    .bind(&operation.kind)
    .bind(operation.price_cents)
    .bind(operation.minutes)
    .bind(&operation.status)
    .bind(&operation.kind)
    .execute(&mut **tx)
    .await;
    unique(persisted)?;
    sqlx::query(
        "INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at)
         VALUES (?, ?, ?, 'card', ?, UTC_TIMESTAMP(3))",
    )
    .bind(operation.charge_order_id)
    .bind(&operation.operation_id)
    .bind(format!("card_{}_{}", operation.kind, operation.status))
    .bind(format!("card={} cents={} minutes={}", operation.card_id, operation.price_cents, operation.minutes))
    .execute(&mut **tx)
    .await?;
    Ok(())
}

pub(super) fn unique(
    result: Result<sqlx::mysql::MySqlQueryResult, sqlx::Error>,
) -> Result<sqlx::mysql::MySqlQueryResult, Error> {
    match result {
        Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            Err(Error::Declined(false))
        }
        Err(error) => Err(error.into()),
        Ok(result) => Ok(result),
    }
}

#[cfg(test)]
mod tests {
    use super::{Error, Package, Session, extend};
    use crate::wallet;
    use serde_json::json;

    /// 验证刷卡加时依赖 charge_order.business_status='charging'，
    /// 成功加时同步更新 payment_order 与 card_charge，且非充电中订单将被拒绝。
    /// 全部写入在单事务内执行并在结尾回滚，不留测试数据。
    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn extend_requires_business_status_charging_and_updates_payment_and_card_charge()
    -> anyhow::Result<()> {
        let db = crate::test_db::single_connection().await?;
        let mut tx = db.begin().await?;

        let user = sqlx::query("INSERT INTO user (openid) VALUES ('test-card-extend')")
            .execute(&mut *tx)
            .await?
            .last_insert_id();
        sqlx::query("INSERT INTO wallet_account (user_id, balance_cents) VALUES (?, 1000)")
            .bind(user)
            .execute(&mut *tx)
            .await?;
        let card = sqlx::query(
            "INSERT INTO online_card (card_no, user_id, status) VALUES ('9000000001', ?, 'active')",
        )
        .bind(user)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        let order = sqlx::query(
            "INSERT INTO charge_order (order_no, user_id, device_id, port_no, port_code, business_status, payment_status, started_at, created_month) \
             VALUES ('C-CARD-EXT-1', ?, 'DEV-CARD', 1, 'DEV-CARD:1', 'charging', 'paid', UTC_TIMESTAMP(3), '2026-12-01')",
        )
        .bind(user)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        let payment = sqlx::query(
            "INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, paid_cents, refunded_cents, status, created_month) \
             VALUES ('P-CARD-EXT-1', 'charge', ?, ?, 'balance', 100, 100, 0, 'paid', '2026-12-01')",
        )
        .bind(order)
        .bind(user)
        .execute(&mut *tx)
        .await?
        .last_insert_id();
        sqlx::query("UPDATE charge_order SET payment_order_id = ? WHERE id = ?")
            .bind(payment)
            .bind(order)
            .execute(&mut *tx)
            .await?;
        let package_json = json!({
            "id": 1,
            "name": "60分钟",
            "mode": "duration",
            "price_cents": 100,
            "minutes": 60
        });
        sqlx::query(
            "INSERT INTO card_charge (charge_order_id, card_id, port_code, paid_cents, purchased_minutes, max_minutes, card_no, wallet_after_cents, package_json) \
             VALUES (?, ?, 'DEV-CARD:1', 100, 60, 240, '9000000001', 900, ?)",
        )
        .bind(order)
        .bind(card)
        .bind(package_json.to_string())
        .execute(&mut *tx)
        .await?;

        let wallet = wallet::lock(&mut tx, user).await?;
        let package: Package = serde_json::from_value(package_json.clone())?;
        let (minutes, cents) = extend(
            &mut tx,
            Session {
                order,
                card,
                purchased: 60,
                maximum: 240,
                package,
            },
            card,
            user,
            &wallet,
        )
        .await?;
        assert_eq!((minutes, cents), (60, 100));

        let (total_cents, paid_cents): (i64, i64) =
            sqlx::query_as("SELECT total_cents, paid_cents FROM payment_order WHERE id = ?")
                .bind(payment)
                .fetch_one(&mut *tx)
                .await?;
        let (card_paid_cents, purchased_minutes): (i64, u16) = sqlx::query_as(
            "SELECT paid_cents, purchased_minutes FROM card_charge WHERE charge_order_id = ?",
        )
        .bind(order)
        .fetch_one(&mut *tx)
        .await?;
        let (biz_status, pay_status): (String, String) = sqlx::query_as(
            "SELECT CAST(business_status AS CHAR), CAST(payment_status AS CHAR) FROM charge_order WHERE id = ?",
        )
        .bind(order)
        .fetch_one(&mut *tx)
        .await?;
        assert_eq!((total_cents, paid_cents), (200, 200));
        assert_eq!((card_paid_cents, purchased_minutes), (200, 120));
        assert_eq!(biz_status, "charging");
        assert_eq!(pay_status, "paid");

        // 订单一旦离开 charging（例如已结束 completed），刷卡加时必须被拒绝。
        sqlx::query("UPDATE charge_order SET business_status = 'completed' WHERE id = ?")
            .bind(order)
            .execute(&mut *tx)
            .await?;
        let package: Package = serde_json::from_value(package_json)?;
        let rejected = extend(
            &mut tx,
            Session {
                order,
                card,
                purchased: 120,
                maximum: 240,
                package,
            },
            card,
            user,
            &wallet,
        )
        .await;
        assert!(matches!(
            rejected,
            Err(Error::Storage(sqlx::Error::RowNotFound))
        ));

        tx.rollback().await?;
        Ok(())
    }
}
