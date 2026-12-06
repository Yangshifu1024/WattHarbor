//! 模板与人工发放和 Go 共用数据库身份和额度锁定规则。

use serde::Serialize;
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow, types::BigDecimal};
use time::{Duration, OffsetDateTime};

use super::{Coupon, Error, Grant, Percent, Update};
use crate::audit::{self, Actor, Change};

const COLUMNS: &str = "SELECT id,name,CAST(discount_type AS CHAR) AS discount_type,discount_value_cents,
 discount_percent,free_minutes,min_charge_cents,valid_hours,total_quota,per_user_quota,CAST(status AS CHAR) AS status,
 start_at,end_at FROM coupon WHERE deleted_at IS NULL";

fn coupon(row: MySqlRow) -> Result<Coupon, sqlx::Error> {
    Ok(Coupon {
        id: row.try_get("id")?,
        name: row.try_get("name")?,
        discount_type: row.try_get("discount_type")?,
        discount_value_cents: row.try_get("discount_value_cents")?,
        discount_percent: row
            .try_get::<Option<BigDecimal>, _>("discount_percent")?
            .map(Percent),
        free_minutes: row.try_get("free_minutes")?,
        min_charge_cents: row.try_get("min_charge_cents")?,
        valid_hours: row.try_get("valid_hours")?,
        total_quota: row.try_get("total_quota")?,
        per_user_quota: row.try_get("per_user_quota")?,
        status: row.try_get("status")?,
        start_at: row.try_get("start_at")?,
        end_at: row.try_get("end_at")?,
    })
}

pub(super) async fn list(pool: &MySqlPool) -> Result<Vec<Coupon>, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(COLUMNS);
    query
        .push(" ORDER BY id DESC")
        .build()
        .try_map(coupon)
        .fetch_all(pool)
        .await
}

pub(super) async fn create(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    request: &str,
    row: &mut Coupon,
) -> Result<(), sqlx::Error> {
    row.id = sqlx::query(
        "INSERT INTO coupon(name,discount_type,discount_value_cents,discount_percent,free_minutes,
         min_charge_cents,valid_hours,total_quota,per_user_quota,status,start_at,end_at)
         VALUES (?,?,?,?,?,?,?,?,?,'active',?,?)",
    )
    .bind(&row.name)
    .bind(&row.discount_type)
    .bind(row.discount_value_cents)
    .bind(row.discount_percent.as_ref().map(|value| &value.0))
    .bind(row.free_minutes)
    .bind(row.min_charge_cents)
    .bind(row.valid_hours)
    .bind(row.total_quota)
    .bind(row.per_user_quota)
    .bind(row.start_at)
    .bind(row.end_at)
    .execute(&mut **tx)
    .await?
    .last_insert_id();
    audit::append(
        tx,
        actor,
        Change {
            module: "coupon",
            action: "create",
            target_id: row.id,
            request_id: request,
            before: Value::Null,
            after: json!(row),
        },
    )
    .await
}

async fn lock(tx: &mut Transaction<'_, MySql>, id: u64) -> Result<Coupon, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(COLUMNS);
    query
        .push(" AND id=")
        .push_bind(id)
        .push(" FOR UPDATE")
        .build()
        .try_map(coupon)
        .fetch_one(&mut **tx)
        .await
}

pub(super) async fn update(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    request: &str,
    id: u64,
    input: &Update,
) -> Result<(), sqlx::Error> {
    let before = lock(tx, id).await?;
    sqlx::query("UPDATE coupon SET name=?,status=? WHERE id=?")
        .bind(&input.name)
        .bind(&input.status)
        .bind(id)
        .execute(&mut **tx)
        .await?;
    audit::append(
        tx,
        actor,
        Change {
            module: "coupon",
            action: "update",
            target_id: id,
            request_id: request,
            before: json!(before),
            after: json!(input),
        },
    )
    .await
}

#[derive(Serialize)]
pub(super) struct Stats {
    total_quota: u32,
    granted_count: i64,
    unused_count: i64,
    used_count: i64,
    expired_count: i64,
    usage_rate: f64,
}

pub(super) async fn stats(pool: &MySqlPool, id: u64) -> Result<Stats, sqlx::Error> {
    let quota: u32 =
        sqlx::query_scalar("SELECT total_quota FROM coupon WHERE id=? AND deleted_at IS NULL")
            .bind(id)
            .fetch_one(pool)
            .await?;
    let (granted, unused, used, expired): (i64,i64,i64,i64) = sqlx::query_as(
        "SELECT COUNT(*),
         CAST(COALESCE(SUM(status IN ('unused','reserved') AND expired_at>UTC_TIMESTAMP(3)),0) AS SIGNED),
         CAST(COALESCE(SUM(status='used'),0) AS SIGNED),
         CAST(COALESCE(SUM(status='expired' OR (status IN ('unused','reserved') AND expired_at<=UTC_TIMESTAMP(3))),0) AS SIGNED)
         FROM coupon_grant WHERE coupon_id=?",
    ).bind(id).fetch_one(pool).await?;
    Ok(Stats {
        total_quota: quota,
        granted_count: granted,
        unused_count: unused,
        used_count: used,
        expired_count: expired,
        usage_rate: if granted == 0 {
            0.0
        } else {
            used as f64 / granted as f64
        },
    })
}

pub(super) async fn grant(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    coupon: u64,
    input: &Grant,
) -> Result<u64, Error> {
    let grant_id = grant_or_replay(tx, coupon, input).await?;
    // 兼容原后台审计。相同请求只发一份券，每次经确认的操作都留痕。
    audit::append(
        tx,
        actor,
        Change {
            module: "coupon",
            action: "grant",
            target_id: coupon,
            request_id: &input.request_id,
            before: Value::Null,
            after: json!({"request_id":input.request_id, "user_id":input.user_id.to_string()}),
        },
    )
    .await?;
    Ok(grant_id)
}

async fn grant_or_replay(
    tx: &mut Transaction<'_, MySql>,
    coupon: u64,
    input: &Grant,
) -> Result<u64, Error> {
    if let Some(id) = replay(tx, coupon, input).await? {
        return Ok(id);
    }
    // 用户先于券模板。活动发券也在资金事务中使用用户和券模板的顺序。
    let state: String = sqlx::query_scalar(
        "SELECT CAST(status AS CHAR) FROM user WHERE id=? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(input.user_id)
    .fetch_one(&mut **tx)
    .await?;
    let row = lock(tx, coupon).await?;
    if let Some(id) = replay(tx, coupon, input).await? {
        return Ok(id);
    }
    let (total, user): (i64, i64) = sqlx::query_as(
        "SELECT COUNT(*),CAST(COALESCE(SUM(user_id=?),0) AS SIGNED)
         FROM coupon_grant WHERE coupon_id=?",
    )
    .bind(input.user_id)
    .bind(coupon)
    .fetch_one(&mut **tx)
    .await?;
    let now = OffsetDateTime::now_utc();
    if state != "active"
        || row.status != "active"
        || row.start_at.is_some_and(|start| now < start)
        || row.end_at.is_some_and(|end| now >= end)
        || (row.total_quota > 0 && total >= i64::from(row.total_quota))
        || user >= i64::from(row.per_user_quota)
    {
        return Err(Error::Conflict);
    }
    let expires = now + Duration::hours(i64::from(row.valid_hours));
    let expires = row.end_at.map_or(expires, |end| end.min(expires));
    let grant_id = sqlx::query(
        "INSERT INTO coupon_grant(coupon_id,user_id,grant_source,status,expired_at,source_event_id)
         VALUES (?,?,'manual','unused',?,?)",
    )
    .bind(coupon)
    .bind(input.user_id)
    .bind(expires)
    .bind(&input.request_id)
    .execute(&mut **tx)
    .await?
    .last_insert_id();
    sqlx::query(
        "INSERT INTO coupon_grant_request(request_id,coupon_id,user_id,coupon_grant_id) VALUES (?,?,?,?)",
    )
    .bind(&input.request_id).bind(coupon).bind(input.user_id).bind(grant_id)
    .execute(&mut **tx).await?;
    Ok(grant_id)
}

async fn replay(
    tx: &mut Transaction<'_, MySql>,
    coupon: u64,
    input: &Grant,
) -> Result<Option<u64>, Error> {
    let prior: Option<(u64, u64, u64)> = sqlx::query_as(
        "SELECT coupon_id,user_id,coupon_grant_id FROM coupon_grant_request WHERE request_id=?",
    )
    .bind(&input.request_id)
    .fetch_optional(&mut **tx)
    .await?;
    match prior {
        Some((template, user, id)) if template == coupon && user == input.user_id => Ok(Some(id)),
        Some(_) => Err(Error::Conflict),
        None => Ok(None),
    }
}
