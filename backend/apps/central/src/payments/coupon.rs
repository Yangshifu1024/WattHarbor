//! 支付确认时在模板、发放记录锁内核销冻结优惠。

use sqlx::{MySql, Row, Transaction};

use super::{Error, payment_now};

struct Grant {
    coupon: u64,
    status: String,
    unexpired: bool,
    used_by: Option<u64>,
    discount_type: String,
    fixed: Option<i64>,
    percent_bp: Option<i64>,
    free_minutes: Option<u32>,
    threshold: i64,
}

/// 与活动发券共用模板在前、发放记录在后的锁顺序。
pub(super) async fn redeem(
    tx: &mut Transaction<'_, MySql>,
    grant_id: u64,
    user: u64,
    payment: u64,
    total: i64,
    expected: i64,
) -> Result<(), Error> {
    let coupon: u64 = sqlx::query_scalar(
        "SELECT coupon_id FROM coupon_grant WHERE id = ? AND user_id = ? AND deleted_at IS NULL",
    )
    .bind(grant_id)
    .bind(user)
    .fetch_optional(&mut **tx)
    .await?
    .ok_or(Error::Coupon)?;
    let _: u64 =
        sqlx::query_scalar("SELECT id FROM coupon WHERE id = ? AND deleted_at IS NULL FOR UPDATE")
            .bind(coupon)
            .fetch_optional(&mut **tx)
            .await?
            .ok_or(Error::Coupon)?;
    let now = payment_now();
    let grant = sqlx::query(
        "SELECT g.coupon_id, CAST(g.status AS CHAR) AS status, g.expired_at > ? AS unexpired, g.used_payment_order_id, \
         CAST(c.discount_type AS CHAR) AS discount_type, c.discount_value_cents, \
         CAST(c.discount_percent * 100 AS SIGNED) AS percent_bp, c.free_minutes, c.min_charge_cents \
         FROM coupon_grant g JOIN coupon c ON c.id = g.coupon_id AND c.deleted_at IS NULL AND c.status = 'active' \
         WHERE g.id = ? AND g.user_id = ? AND g.coupon_id = ? AND g.deleted_at IS NULL FOR UPDATE",
    ).bind(now).bind(grant_id).bind(user).bind(coupon).try_map(|row: sqlx::mysql::MySqlRow| Ok(Grant {
        coupon: row.try_get("coupon_id")?, status: row.try_get("status")?,
        unexpired: row.try_get("unexpired")?, used_by: row.try_get("used_payment_order_id")?,
        discount_type: row.try_get("discount_type")?, fixed: row.try_get("discount_value_cents")?,
        percent_bp: row.try_get("percent_bp")?, free_minutes: row.try_get("free_minutes")?,
        threshold: row.try_get("min_charge_cents")?,
    })).fetch_optional(&mut **tx).await?.ok_or(Error::Coupon)?;
    let reference = format!("PENDING-{payment}");
    if grant.status == "used" && grant.used_by == Some(payment) {
        let existing: Option<(u64, u64, i64, String)> = sqlx::query_as(
            "SELECT coupon_id, user_id, discount_cents, order_no FROM coupon_redemption \
             WHERE biz_type = 'charge' AND biz_id = ? FOR UPDATE",
        )
        .bind(payment)
        .fetch_optional(&mut **tx)
        .await?;
        if existing == Some((grant.coupon, user, expected, reference)) {
            return Ok(());
        }
        return Err(Error::Coupon);
    }
    if grant.status != "unused" || !grant.unexpired || total <= 0 || grant.threshold > total {
        return Err(Error::Coupon);
    }
    let discount = match grant.discount_type.as_str() {
        "amount" => grant
            .fixed
            .filter(|value| *value > 0)
            .map(|value| value.min(total)),
        "percentage" => grant
            .percent_bp
            .filter(|rate| (1..10_000).contains(rate))
            .map(|rate| {
                let keep = ((i128::from(total) * i128::from(rate) + 5000) / 10_000) as i64;
                total - keep
            }),
        "time_free" => grant.free_minutes.filter(|minutes| *minutes > 0).map(|_| 0),
        _ => None,
    };
    if discount != Some(expected) {
        return Err(Error::Coupon);
    }
    let update = sqlx::query(
        "UPDATE coupon_grant SET status = 'used', used_payment_order_id = ?, used_at = ? \
         WHERE id = ? AND user_id = ? AND status = 'unused'",
    )
    .bind(payment)
    .bind(now)
    .bind(grant_id)
    .bind(user)
    .execute(&mut **tx)
    .await?;
    if update.rows_affected() != 1 {
        return Err(Error::Coupon);
    }
    sqlx::query(
        "INSERT INTO coupon_redemption (coupon_id, user_id, biz_type, biz_id, discount_cents, order_no) \
         VALUES (?, ?, 'charge', ?, ?, ?)",
    ).bind(grant.coupon).bind(user).bind(payment).bind(expected).bind(reference).execute(&mut **tx).await?;
    Ok(())
}
