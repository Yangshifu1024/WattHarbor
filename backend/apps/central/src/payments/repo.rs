//! 已验签的到账、原支付意图和权益同事务更新。

use backend_infra::mysql::begin_read_committed;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use sqlx::{MySql, MySqlPool, Row, Transaction, mysql::MySqlRow, types::Json};
use time::{Duration, OffsetDateTime, PrimitiveDateTime, UtcOffset};

use super::{Error, Reply, coupon};
use crate::{marketing, outbox, payment_channel::VerifiedPayment, wallet};

pub(super) struct Payment {
    id: u64,
    user: u64,
    biz: u64,
    kind: String,
    status: String,
    transaction: Option<String>,
    total: i64,
    paid: i64,
}

struct Intent {
    id: String,
    user: u64,
    payment: u64,
    port: u8,
    device: String,
    port_code: String,
    total: i64,
    discount: i64,
    openid: Vec<u8>,
    status: String,
    expires: PrimitiveDateTime,
    order: Option<u64>,
    coupon: Option<u64>,
    mode: u8,
    quantity: u16,
    snapshot: Json<Value>,
}

/// apply 把已验签的到账写入支付、业务单和幂等记录。
/// 入参 `pool` 为 Central 库。`verified` 含商户、应用、商户单号、渠道交易号、openid、人民币分和支付时间。
/// 商户号和应用由验签层核对，这里继续核对商户单、应付金额和付款身份，通过后才入账。
/// 成功返回到账结果；已入账且内容一致时 `replayed` 为真，不重复记账。
/// 金额、openid 或请求摘要与已保存意向永久不一致时返回 [`Error::Mismatch`]，事务回滚且不入账。
/// 支付单或意向不存在、唯一键冲突、锁内状态变化返回 [`Error::Conflict`]。数据库错误返回 [`Error::Storage`]。
/// 事务为 READ COMMITTED。充值先锁钱包再锁支付单；充电只锁支付单和意向。失败时释放事务并回滚。
pub(super) async fn apply(pool: &MySqlPool, verified: &VerifiedPayment) -> Result<Reply, Error> {
    if !valid(verified) {
        return Err(Error::Conflict);
    }
    let at = utc_millis(verified.at).ok_or(Error::Conflict)?;
    let digest = digest(verified);
    // 同用户的充值、退款先锁钱包，再锁支付及业务申请。普通充电不修改钱包。
    let reference: Option<(u64, u64, String, String)> = sqlx::query_as(
        "SELECT id, user_id, CAST(biz_type AS CHAR), CAST(status AS CHAR) FROM payment_order \
         WHERE order_no = ? AND pay_method = 'wechat' AND deleted_at IS NULL LIMIT 1",
    )
    .bind(&verified.order_no)
    .fetch_optional(pool)
    .await?;
    // 通知可能早于支付单提交到达。缺单保持可重试，不记成永久拒绝。
    let (payment_id, user, kind, status) = reference.ok_or(Error::Conflict)?;
    let mut tx = begin_read_committed(pool).await?;
    let mut wallet = if kind == "wallet_recharge" && status == "initiated" {
        Some(wallet::lock(&mut tx, user).await?)
    } else {
        None
    };
    let payment = lock_payment(&mut tx, payment_id, &verified.order_no).await?;
    // 锁前后用户或用途变化属于状态竞争。金额与通知不一致时，同一报文永远不能入账。
    if payment.user != user || payment.kind != kind {
        return Err(Error::Conflict);
    }
    if payment.total != verified.cents {
        return Err(Error::Mismatch(super::MismatchKind::Amount));
    }
    let previous: Option<(Option<String>,)> = sqlx::query_as(
        "SELECT request_digest FROM payment_callback_idempotent WHERE wechat_transaction_id = ?",
    )
    .bind(&verified.transaction)
    .fetch_optional(&mut *tx)
    .await?;
    // 摘要含商户、应用、openid、单号、交易号和金额。已保存且不同才是永久不一致；空摘要仍可重试。
    if let Some((saved,)) = &previous {
        match saved.as_deref() {
            Some(saved) if saved != digest => {
                return Err(Error::Mismatch(super::MismatchKind::Digest));
            }
            None => return Err(Error::Conflict),
            Some(_) => {}
        }
    }
    let already = matches!(
        payment.status.as_str(),
        "paid" | "partial_refunded" | "refunded"
    );
    if already {
        // 幂等记录或渠道交易号不完整时保留重试，避免把另一笔交易静默应答掉。
        if previous.is_none() || payment.transaction.as_deref() != Some(&verified.transaction) {
            return Err(Error::Conflict);
        }
        if payment.paid != verified.cents {
            return Err(Error::Mismatch(super::MismatchKind::Amount));
        }
    } else if payment.status != "initiated"
        || payment.biz != 0
        || payment.paid != 0
        || previous.is_some()
    {
        return Err(Error::Conflict);
    }

    let reply = match payment.kind.as_str() {
        "charge" => charge(&mut tx, &payment, verified, &digest, at, already).await?,
        "wallet_recharge" => {
            recharge(&mut tx, &payment, verified, &digest, at, wallet.as_mut()).await?
        }
        _ => return Err(Error::Conflict),
    };
    tx.commit().await?;
    Ok(reply)
}

async fn lock_payment(
    tx: &mut Transaction<'_, MySql>,
    id: u64,
    order: &str,
) -> Result<Payment, Error> {
    sqlx::query(
        "SELECT id, user_id, biz_id, CAST(biz_type AS CHAR) AS kind, CAST(status AS CHAR) AS status, \
         wechat_transaction_id, total_cents, paid_cents FROM payment_order \
         WHERE id = ? AND order_no = ? AND pay_method = 'wechat' AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    ).bind(id).bind(order).try_map(|row: MySqlRow| Ok(Payment {
        id: row.try_get("id")?, user: row.try_get("user_id")?, biz: row.try_get("biz_id")?,
        kind: row.try_get("kind")?, status: row.try_get("status")?, transaction: row.try_get("wechat_transaction_id")?,
        total: row.try_get("total_cents")?, paid: row.try_get("paid_cents")?,
    })).fetch_optional(&mut **tx).await?.ok_or(Error::Conflict)
}

async fn lock_intent(tx: &mut Transaction<'_, MySql>, no: &str) -> Result<Intent, Error> {
    sqlx::query(
        "SELECT intent_id, user_id, payment_order_id, port_no, device_id, port_code, total_cents, discount_cents, openid, \
         CAST(status AS CHAR) AS status, expires_at, charge_order_id, coupon_grant_id, charge_mode, charge_quantity, pricing_snapshot \
         FROM charge_payment_intent WHERE merchant_order_no = ? FOR UPDATE",
    ).bind(no).try_map(|row: MySqlRow| Ok(Intent {
        id: row.try_get("intent_id")?, user: row.try_get("user_id")?, payment: row.try_get("payment_order_id")?,
        port: row.try_get("port_no")?, device: row.try_get("device_id")?, port_code: row.try_get("port_code")?,
        total: row.try_get("total_cents")?, discount: row.try_get("discount_cents")?, openid: row.try_get("openid")?,
        status: row.try_get("status")?, expires: row.try_get("expires_at")?, order: row.try_get("charge_order_id")?,
        coupon: row.try_get("coupon_grant_id")?, mode: row.try_get("charge_mode")?,
        quantity: row.try_get("charge_quantity")?, snapshot: row.try_get("pricing_snapshot")?,
    })).fetch_optional(&mut **tx).await?.ok_or(Error::Conflict)
}

async fn charge(
    tx: &mut Transaction<'_, MySql>,
    payment: &Payment,
    verified: &VerifiedPayment,
    digest: &str,
    at: PrimitiveDateTime,
    already: bool,
) -> Result<Reply, Error> {
    let intent = lock_intent(tx, &verified.order_no).await?;
    // openid 和意向应付金额与通知不一致时不入账。归属、端口或数量异常仍可重试。
    if intent.openid.as_slice() != verified.openid.as_bytes() {
        return Err(Error::Mismatch(super::MismatchKind::Openid));
    }
    // 渠道实收必须等于标价减去已保存折扣。标价本身可以高于实付，这不是金额冲突。
    let payable = coupon::payable_cents(intent.total, intent.discount).ok_or(Error::Conflict)?;
    if payable != payment.total || verified.cents != payable {
        return Err(Error::Mismatch(super::MismatchKind::Amount));
    }
    if intent.payment != payment.id
        || intent.user != payment.user
        || intent.quantity == 0
        || intent.port == 0
        || payment.id > i64::MAX as u64
    {
        return Err(Error::Conflict);
    }
    if already {
        if intent.status == "refund_required" && intent.order.is_none() && payment.biz == 0 {
            return Ok(Reply {
                refund_required: true,
                replayed: true,
                ..Reply::default()
            });
        }
        if intent.status != "paid" || intent.order != Some(payment.biz) || payment.biz == 0 {
            return Err(Error::Conflict);
        }
        let number: String = sqlx::query_scalar(
            "SELECT order_no FROM charge_order WHERE id = ? AND payment_order_id = ? AND deleted_at IS NULL LIMIT 1",
        ).bind(payment.biz).bind(payment.id).fetch_one(&mut **tx).await?;
        return Ok(Reply {
            charge_order_id: Some(payment.biz),
            charge_order_no: Some(number),
            replayed: true,
            ..Reply::default()
        });
    }
    mark_paid(tx, payment, verified, digest, at).await?;
    if intent.status != "initiated" || at > intent.expires || super::payment_now() > intent.expires
    {
        if let Some(grant) = intent.coupon.filter(|grant| *grant > 0) {
            coupon::release_reservation(tx, grant, intent.user, &intent.id).await?;
        }
        late_refund(tx, &intent, payment, digest, at).await?;
        return Ok(Reply {
            refund_required: true,
            ..Reply::default()
        });
    }
    let (id, number) = create_order(tx, &intent, payment, at).await?;
    if let Some(grant) = intent.coupon.filter(|grant| *grant > 0) {
        coupon::redeem(
            tx,
            coupon::Redemption {
                grant,
                user: intent.user,
                payment: payment.id,
                intent: &intent.id,
                total: intent.total,
                discount: intent.discount,
                order_no: &number,
            },
        )
        .await?;
    }
    let event = format!("P{}", &digest[..32]);
    sqlx::query(
        "INSERT INTO charge_event_log (charge_order_id, event_id, event, actor, detail, occurred_at) \
         VALUES (?, ?, 'payment_confirmed', 'payment_callback', 'verified payment callback', ?)",
    ).bind(id).bind(&event).bind(at).execute(&mut **tx).await?;
    outbox::append(tx, &event, "charge_payment_confirmed_stream", json!({
        "event_id":event, "charge_order_id": id, "order_no": number, "payment_order_id": payment.id
    })).await?;
    Ok(Reply {
        charge_order_id: Some(id),
        charge_order_no: Some(number),
        ..Reply::default()
    })
}

async fn mark_paid(
    tx: &mut Transaction<'_, MySql>,
    payment: &Payment,
    verified: &VerifiedPayment,
    digest: &str,
    at: PrimitiveDateTime,
) -> Result<(), Error> {
    let receipt = sqlx::query(
        "INSERT INTO payment_callback_idempotent (wechat_transaction_id, request_digest) VALUES (?, ?)",
    ).bind(&verified.transaction).bind(digest).execute(&mut **tx).await;
    match receipt {
        // 同一渠道交易号并发插入时保持可重试。已提交的一方完成入账，失败方重放后按已支付返回。
        Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            return Err(Error::Conflict);
        }
        Err(error) => return Err(error.into()),
        Ok(_) => {}
    }
    let updated = sqlx::query(
        "UPDATE payment_order SET status = 'paid', paid_cents = ?, wechat_transaction_id = ?, paid_at = ? \
         WHERE id = ? AND order_no = ? AND status = 'initiated' AND total_cents = ? AND paid_cents = 0",
    ).bind(verified.cents).bind(&verified.transaction).bind(at).bind(payment.id).bind(&verified.order_no)
        .bind(verified.cents).execute(&mut **tx).await?;
    // 条件更新未命中表示锁内状态已变化。回滚后由重试读取最新状态，不把本次记成永久拒绝。
    if updated.rows_affected() != 1 {
        return Err(Error::Conflict);
    }
    Ok(())
}

async fn late_refund(
    tx: &mut Transaction<'_, MySql>,
    intent: &Intent,
    payment: &Payment,
    digest: &str,
    at: PrimitiveDateTime,
) -> Result<(), Error> {
    let changed = sqlx::query(
        "UPDATE charge_payment_intent SET status = 'refund_required', paid_at = ? \
         WHERE intent_id = ? AND status IN ('initiated','expired') AND charge_order_id IS NULL",
    )
    .bind(at)
    .bind(&intent.id)
    .execute(&mut **tx)
    .await?;
    if changed.rows_affected() != 1 {
        return Err(Error::Conflict);
    }
    let event = format!("R{}", &digest[..32]);
    let refund = format!("REF{}", &digest[..32]);
    crate::charging::funding::record(
        tx,
        crate::charging::funding::Refund {
            number: &refund,
            payment: payment.id,
            user: intent.user,
            order: 0,
            cents: payment.total,
            reason: "payment arrived after intent expired",
            status: "pending",
        },
    )
    .await?;
    // 迟到到账只退渠道实收。优惠从未入账，不能退成现金。
    outbox::append(tx, &event, "refund_required_stream", json!({
        "event_id":event, "refund_no":refund, "payment_order_id":payment.id, "amount_cents":payment.total
    })).await?;
    Ok(())
}

async fn create_order(
    tx: &mut Transaction<'_, MySql>,
    intent: &Intent,
    payment: &Payment,
    at: PrimitiveDateTime,
) -> Result<(u64, String), Error> {
    let number = charge_number(&intent.device, intent.port).ok_or(Error::OrderNumber)?;
    let existing: bool = sqlx::query_scalar(
        "SELECT EXISTS (SELECT 1 FROM charge_order WHERE order_no = ? AND deleted_at IS NULL)",
    )
    .bind(&number)
    .fetch_one(&mut **tx)
    .await?;
    if existing {
        return Err(Error::OrderNumber);
    }
    let inserted = sqlx::query(
        "INSERT INTO charge_order (order_no, user_id, device_id, port_no, port_code, payment_order_id, \
         status, payment_status, charge_mode, charge_quantity, discount_cents, created_month) \
         VALUES (?, ?, ?, ?, ?, ?, 'paid', 'paid', ?, ?, ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)",
    ).bind(&number).bind(intent.user).bind(&intent.device).bind(intent.port).bind(&intent.port_code).bind(payment.id)
        .bind(intent.mode).bind(intent.quantity).bind(intent.discount).execute(&mut **tx).await?;
    let id = inserted.last_insert_id();
    if id == 0 || id > i64::MAX as u64 {
        return Err(Error::Conflict);
    }
    sqlx::query(
        "INSERT INTO charge_order_pricing (charge_order_id, payment_intent_id, user_id, port_code, pricing_snapshot) \
         VALUES (?, ?, ?, ?, ?)",
    ).bind(id).bind(&intent.id).bind(intent.user).bind(&intent.port_code).bind(&intent.snapshot).execute(&mut **tx).await?;
    let linked = sqlx::query(
        "UPDATE payment_order SET biz_id = ? WHERE id = ? AND biz_id = 0 AND status = 'paid'",
    )
    .bind(id)
    .bind(payment.id)
    .execute(&mut **tx)
    .await?;
    let changed = sqlx::query(
        "UPDATE charge_payment_intent SET status = 'paid', paid_at = ?, charge_order_id = ? \
         WHERE intent_id = ? AND status = 'initiated' AND charge_order_id IS NULL",
    )
    .bind(at)
    .bind(id)
    .bind(&intent.id)
    .execute(&mut **tx)
    .await?;
    if linked.rows_affected() != 1 || changed.rows_affected() != 1 {
        return Err(Error::Conflict);
    }
    Ok((id, number))
}

async fn recharge(
    tx: &mut Transaction<'_, MySql>,
    payment: &Payment,
    verified: &VerifiedPayment,
    digest: &str,
    at: PrimitiveDateTime,
    wallet: Option<&mut wallet::LockedWallet>,
) -> Result<Reply, Error> {
    let (id, user, cents): (String, u64, i64) = sqlx::query_as(
        "SELECT request_id, user_id, amount_cents FROM wallet_recharge_request WHERE payment_order_id = ? LIMIT 1 FOR UPDATE",
    ).bind(payment.id).fetch_optional(&mut **tx).await?.ok_or(Error::Conflict)?;
    let openid: Option<Vec<u8>> =
        sqlx::query_scalar("SELECT openid FROM user WHERE id = ? AND deleted_at IS NULL")
            .bind(user)
            .fetch_optional(&mut **tx)
            .await?;
    // 充值申请金额单位为分。用户行缺失按可重试冲突返回；openid 存在但不一致才永久拒绝。
    if cents != verified.cents {
        return Err(Error::Mismatch(super::MismatchKind::Amount));
    }
    let Some(saved_openid) = openid else {
        return Err(Error::Conflict);
    };
    if saved_openid.as_slice() != verified.openid.as_bytes() {
        return Err(Error::Mismatch(super::MismatchKind::Openid));
    }
    if payment.user != user {
        return Err(Error::Conflict);
    }
    if payment.status != "initiated" {
        return Ok(Reply {
            replayed: true,
            ..Reply::default()
        });
    }
    let wallet = wallet.ok_or(Error::Conflict)?;
    mark_paid(tx, payment, verified, digest, at).await?;
    let first_recharge = wallet
        .credit_recharge(
            tx,
            cents,
            &id,
            &format!("RC{}", digest[..32].to_ascii_uppercase()),
        )
        .await?;
    if first_recharge {
        marketing::grant_for(
            tx,
            "first_recharge",
            user,
            &format!("recharge:{id}"),
            cents,
            at,
        )
        .await?;
    }
    let event = format!("W{}", &digest[..32]);
    outbox::append(tx, &event, "wallet_recharge_settled_stream", json!({
        "event_id":event, "user_id":user, "payment_order_id":payment.id, "recharge_request_id":id, "amount_cents":cents
    })).await?;
    Ok(Reply::default())
}

fn valid(verified: &VerifiedPayment) -> bool {
    [
        verified.provider,
        &verified.merchant,
        &verified.app,
        &verified.order_no,
        &verified.transaction,
        &verified.openid,
    ]
    .iter()
    .all(|value| !value.is_empty() && !value.contains('\0'))
        && verified.order_no.len() <= 64
        && verified.transaction.len() <= 64
        && verified.cents > 0
        && verified.at.unix_timestamp() != -62_135_596_800
        && verified.at <= OffsetDateTime::now_utc() + Duration::minutes(5)
}

pub(super) fn utc_millis(at: OffsetDateTime) -> Option<PrimitiveDateTime> {
    let at = at
        .checked_to_offset(UtcOffset::UTC)?
        .replace_nanosecond(u32::from(at.millisecond()) * 1_000_000)
        .ok()?;
    Some(PrimitiveDateTime::new(at.date(), at.time()))
}

/// 与 Go 包含同样的七个字段，重放可使用不同查询时间。
pub(super) fn digest(verified: &VerifiedPayment) -> String {
    let fields = [
        verified.provider,
        &verified.merchant,
        &verified.app,
        &verified.openid,
        &verified.order_no,
        &verified.transaction,
        &verified.cents.to_string(),
    ];
    hex::encode(Sha256::digest(fields.join("\0")))
}

pub(crate) fn charge_number(device: &str, port: u8) -> Option<String> {
    if device.is_empty()
        || !(1..=99).contains(&port)
        || !device
            .chars()
            .all(|c| c.is_alphabetic() || c.is_numeric() || matches!(c, '_' | '-'))
    {
        return None;
    }
    let offset = UtcOffset::from_hms(8, 0, 0).ok()?;
    let now = OffsetDateTime::now_utc().to_offset(offset);
    let number = format!(
        "C{:04}{:02}{:02}{:02}{:02}{:02}{device}{port:02}",
        now.year(),
        u8::from(now.month()),
        now.day(),
        now.hour(),
        now.minute(),
        now.second()
    );
    (number.len() <= 64).then_some(number)
}

#[cfg(test)]
mod recharge_tests {
    use super::*;
    use sqlx::Acquire;

    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn first_recharge_grants_one_coupon_across_retries_and_new_orders() -> anyhow::Result<()>
    {
        let db = crate::test_db::single_connection().await?;
        let mut tx = db.begin().await?;
        let user = sqlx::query("INSERT INTO user (openid) VALUES ('test-first-recharge')")
            .execute(&mut *tx)
            .await?
            .last_insert_id();
        sqlx::query("INSERT INTO wallet_account (user_id) VALUES (?)")
            .bind(user)
            .execute(&mut *tx)
            .await?;
        let coupon = sqlx::query("INSERT INTO coupon (name, discount_type, discount_value_cents, per_user_quota) VALUES ('fixture','amount',10,5)")
            .execute(&mut *tx).await?.last_insert_id();
        sqlx::query("INSERT INTO coupon_activity_rule (name, trigger_type, coupon_id, per_user_limit, start_at, end_at) VALUES ('fixture','first_recharge',?,5,UTC_DATE() - INTERVAL 1 DAY,UTC_DATE() + INTERVAL 1 DAY)")
            .bind(coupon).execute(&mut *tx).await?;
        let mut wallet = wallet::lock(&mut tx, user).await?;
        wallet
            .refund(&mut tx, 40, "test-earlier-refund", "fixture")
            .await?;

        for (index, cents) in [(1, 100), (2, 50)] {
            let verified = VerifiedPayment {
                provider: "mock",
                merchant: "fixture".into(),
                app: "fixture".into(),
                order_no: format!("first-recharge-{index}"),
                transaction: format!("fixture-txn-{index}"),
                openid: "test-first-recharge".into(),
                cents,
                at: OffsetDateTime::now_utc(),
            };
            let digest = digest(&verified);
            let at = utc_millis(verified.at).unwrap();
            let id = sqlx::query("INSERT INTO payment_order (order_no, biz_type, biz_id, user_id, pay_method, total_cents, created_month) VALUES (?, 'wallet_recharge', 0, ?, 'wechat', ?, UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY)")
                .bind(&verified.order_no).bind(user).bind(cents).execute(&mut *tx).await?.last_insert_id();
            sqlx::query("INSERT INTO wallet_recharge_request (request_id, user_id, amount_cents, payment_order_id) VALUES (?,?,?,?)")
                .bind(&verified.order_no).bind(user).bind(cents).bind(id).execute(&mut *tx).await?;
            let payment = lock_payment(&mut tx, id, &verified.order_no).await?;
            if index == 1 {
                let mut attempt = tx.begin().await?;
                let mut wallet = wallet::lock(&mut attempt, user).await?;
                recharge(
                    &mut attempt,
                    &payment,
                    &verified,
                    &digest,
                    at,
                    Some(&mut wallet),
                )
                .await?;
                attempt.rollback().await?;
            }
            let mut wallet = wallet::lock(&mut tx, user).await?;
            recharge(&mut tx, &payment, &verified, &digest, at, Some(&mut wallet)).await?;
            let paid = lock_payment(&mut tx, id, &verified.order_no).await?;
            assert!(
                recharge(&mut tx, &paid, &verified, &digest, at, None)
                    .await?
                    .replayed
            );
            let grants: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM coupon_grant WHERE coupon_id = ? AND user_id = ?",
            )
            .bind(coupon)
            .bind(user)
            .fetch_one(&mut *tx)
            .await?;
            assert_eq!(grants, 1);
        }
        let balance: i64 =
            sqlx::query_scalar("SELECT balance_cents FROM wallet_account WHERE user_id = ?")
                .bind(user)
                .fetch_one(&mut *tx)
                .await?;
        assert_eq!(balance, 190);
        tx.rollback().await?;
        Ok(())
    }
}
