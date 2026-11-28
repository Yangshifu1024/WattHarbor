//! 计费入账在同一事务内执行订单门槛和节日发券规则。

use std::collections::BTreeMap;

use sha2::{Digest, Sha256};
use sqlx::{MySql, QueryBuilder, Row, Transaction, mysql::MySqlRow};
use time::{Duration, OffsetDateTime, PrimitiveDateTime};

use super::Error;

struct Rule {
    id: u64,
    coupon: u64,
    inviter_coupon: Option<u64>,
    total_limit: i32,
    user_limit: i32,
    end: PrimitiveDateTime,
}

struct Coupon {
    id: u64,
    hours: u32,
    end: Option<PrimitiveDateTime>,
}

pub(super) async fn apply(
    tx: &mut Transaction<'_, MySql>,
    user: u64,
    order_no: &str,
    total_cents: i64,
    now: PrimitiveDateTime,
) -> Result<(), Error> {
    for trigger in ["threshold_redeem", "holiday"] {
        let rules = lock_rules(tx, trigger, total_cents, now).await?;
        let coupons = lock_coupons(tx, &rules, now).await?;
        for rule in rules {
            grant(tx, &rule, coupons.get(&rule.coupon), user, order_no, now).await?;
        }
    }
    Ok(())
}

/// 先选候选，再按主键顺序锁定并复核，保持 Go 修改规则及发券的锁顺序。
async fn lock_rules(
    tx: &mut Transaction<'_, MySql>,
    trigger: &str,
    amount: i64,
    now: PrimitiveDateTime,
) -> Result<Vec<Rule>, sqlx::Error> {
    const MATCH: &str = "trigger_type = ? AND status = 'active' AND deleted_at IS NULL \
        AND start_at <= ? AND end_at > ? AND (? <> 'threshold_redeem' OR (threshold_cents > 0 AND threshold_cents <= ?))";
    let mut candidates = QueryBuilder::<MySql>::new("SELECT id FROM coupon_activity_rule WHERE ");
    candidates.push(MATCH).push(" ORDER BY id");
    let ids = candidates
        .build_query_scalar::<u64>()
        .bind(trigger)
        .bind(now)
        .bind(now)
        .bind(trigger)
        .bind(amount)
        .fetch_all(&mut **tx)
        .await?;
    if ids.is_empty() {
        return Ok(Vec::new());
    }
    let mut locked = QueryBuilder::<MySql>::new(
        "SELECT id, coupon_id, inviter_coupon_id, max_grants, per_user_limit, end_at \
         FROM coupon_activity_rule FORCE INDEX (PRIMARY) WHERE id IN (",
    );
    let mut list = locked.separated(", ");
    for id in ids {
        list.push_bind(id);
    }
    locked
        .push(") AND ")
        .push(MATCH)
        .push(" ORDER BY id FOR UPDATE");
    locked
        .build()
        .bind(trigger)
        .bind(now)
        .bind(now)
        .bind(trigger)
        .bind(amount)
        .try_map(|row: MySqlRow| {
            Ok(Rule {
                id: row.try_get("id")?,
                coupon: row.try_get("coupon_id")?,
                inviter_coupon: row.try_get("inviter_coupon_id")?,
                total_limit: row.try_get("max_grants")?,
                user_limit: row.try_get("per_user_limit")?,
                end: row.try_get("end_at")?,
            })
        })
        .fetch_all(&mut **tx)
        .await
}

async fn lock_coupons(
    tx: &mut Transaction<'_, MySql>,
    rules: &[Rule],
    now: PrimitiveDateTime,
) -> Result<BTreeMap<u64, Coupon>, sqlx::Error> {
    let mut ids: Vec<u64> = rules
        .iter()
        .flat_map(|rule| [Some(rule.coupon), rule.inviter_coupon])
        .flatten()
        .collect();
    ids.sort_unstable();
    ids.dedup();
    if ids.is_empty() {
        return Ok(BTreeMap::new());
    }
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT id, CAST(status AS CHAR) AS status, valid_hours, start_at, end_at \
         FROM coupon FORCE INDEX (PRIMARY) WHERE deleted_at IS NULL AND id IN (",
    );
    let mut list = query.separated(", ");
    for id in ids {
        list.push_bind(id);
    }
    query.push(") ORDER BY id FOR UPDATE");
    let coupons = query
        .build()
        .try_map(|row: MySqlRow| {
            let status: String = row.try_get("status")?;
            let starts: Option<PrimitiveDateTime> = row.try_get("start_at")?;
            let end: Option<PrimitiveDateTime> = row.try_get("end_at")?;
            if status != "active"
                || starts.is_some_and(|value| value > now)
                || end.is_some_and(|value| value <= now)
            {
                return Ok(None);
            }
            Ok(Some(Coupon {
                id: row.try_get("id")?,
                hours: row.try_get("valid_hours")?,
                end,
            }))
        })
        .fetch_all(&mut **tx)
        .await?;
    Ok(coupons
        .into_iter()
        .flatten()
        .map(|coupon| (coupon.id, coupon))
        .collect())
}

async fn grant(
    tx: &mut Transaction<'_, MySql>,
    rule: &Rule,
    coupon: Option<&Coupon>,
    user: u64,
    order_no: &str,
    now: PrimitiveDateTime,
) -> Result<(), Error> {
    let identity = format!("{}\0{user}\0order:{order_no}", rule.id);
    let digest = Sha256::digest(identity.as_bytes());
    let event = hex::encode(&digest[..16]);
    let existing: Option<u64> = sqlx::query_scalar(
        "SELECT user_id FROM coupon_grant_request WHERE request_id = ? FOR SHARE",
    )
    .bind(&event)
    .fetch_optional(&mut **tx)
    .await?;
    if let Some(granted_to) = existing {
        return if granted_to == user {
            Ok(())
        } else {
            Err(Error::Conflict)
        };
    }
    let Some(coupon) = coupon else {
        return Ok(());
    };
    if rule.total_limit > 0 {
        let used: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM coupon_grant \
             WHERE coupon_id = ? AND grant_source = 'activity' AND deleted_at IS NULL FOR UPDATE",
        )
        .bind(coupon.id)
        .fetch_one(&mut **tx)
        .await?;
        if used >= i64::from(rule.total_limit) {
            return Ok(());
        }
    }
    let used: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM coupon_grant WHERE coupon_id = ? AND user_id = ? AND deleted_at IS NULL FOR UPDATE",
    ).bind(coupon.id).bind(user).fetch_one(&mut **tx).await?;
    if used >= i64::from(rule.user_limit.max(1)) {
        return Ok(());
    }
    let expires = now
        .checked_add(Duration::hours(i64::from(coupon.hours)))
        .map_or(rule.end, |after| after.min(rule.end));
    let expires = coupon.end.map_or(expires, |end| expires.min(end));
    let insert = sqlx::query(
        "INSERT INTO coupon_grant (coupon_id, user_id, grant_source, status, expired_at, source_event_id) \
         VALUES (?, ?, 'activity', 'unused', ?, ?)",
    ).bind(coupon.id).bind(user).bind(expires).bind(&event).execute(&mut **tx).await;
    let grant = match insert {
        Ok(grant) => grant,
        Err(sqlx::Error::Database(error)) if error.is_unique_violation() => return Ok(()),
        Err(error) => return Err(error.into()),
    };
    sqlx::query(
        "INSERT INTO coupon_grant_request (request_id, coupon_id, user_id, coupon_grant_id) VALUES (?, ?, ?, ?)",
    ).bind(event).bind(coupon.id).bind(user).bind(grant.last_insert_id()).execute(&mut **tx).await?;
    Ok(())
}

pub(super) fn now() -> PrimitiveDateTime {
    let utc = OffsetDateTime::now_utc();
    PrimitiveDateTime::new(utc.date(), utc.time())
}
