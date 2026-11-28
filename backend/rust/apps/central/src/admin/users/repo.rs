//! 终端用户及其钱包、订单、券与充值统计的只读查询。

use std::collections::HashMap;

use serde::Serialize;
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow};
use time::{OffsetDateTime, PrimitiveDateTime};

use crate::{
    paging::{Page, like_pattern},
    user::valid_phone,
};

const USER: &str =
    "SELECT id,openid,unionid,nickname,avatar_url,phone,CAST(gender AS CHAR) AS gender,
 CAST(status AS CHAR) AS status,first_seen_at,last_login_at,inviter_id,created_at FROM `user`";

#[derive(Serialize)]
pub(super) struct User {
    id: String,
    openid: String,
    union_id: Option<String>,
    nickname: Option<String>,
    avatar_url: Option<String>,
    gender: String,
    status: String,
    #[serde(with = "time::serde::rfc3339")]
    first_seen_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    last_login_at: Option<OffsetDateTime>,
    inviter_id: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    phone: String,
    phone_bound: bool,
    balance_cents: i64,
    frozen_cents: i64,
    order_count: i64,
    total_cents: i64,
    #[serde(with = "time::serde::rfc3339::option")]
    last_order_at: Option<OffsetDateTime>,
}

impl User {
    fn read(row: MySqlRow) -> Result<(u64, User), sqlx::Error> {
        let id: u64 = row.try_get("id")?;
        let phone = row
            .try_get::<Option<String>, _>("phone")?
            .unwrap_or_default();
        Ok((
            id,
            User {
                id: id.to_string(),
                openid: String::from_utf8_lossy(&row.try_get::<Vec<u8>, _>("openid")?).into_owned(),
                union_id: row
                    .try_get::<Option<Vec<u8>>, _>("unionid")?
                    .map(|value| String::from_utf8_lossy(&value).into_owned()),
                nickname: row.try_get("nickname")?,
                avatar_url: row.try_get("avatar_url")?,
                gender: row.try_get("gender")?,
                status: row.try_get("status")?,
                first_seen_at: timestamp(&row, "first_seen_at")?,
                last_login_at: optional_timestamp(&row, "last_login_at")?,
                inviter_id: row
                    .try_get::<Option<u64>, _>("inviter_id")?
                    .map(|id| id.to_string()),
                created_at: timestamp(&row, "created_at")?,
                phone_bound: !phone.is_empty(),
                phone,
                balance_cents: 0,
                frozen_cents: 0,
                order_count: 0,
                total_cents: 0,
                last_order_at: None,
            },
        ))
    }
}

pub(super) async fn list(
    db: &MySqlPool,
    page: &Page,
    keyword: &str,
    status: &str,
) -> Result<(Vec<User>, i64), sqlx::Error> {
    let pattern = like_pattern(keyword);
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*) FROM `user`");
    let mut rows = QueryBuilder::<MySql>::new(USER);
    for query in [&mut count, &mut rows] {
        query.push(" WHERE deleted_at IS NULL");
        if !status.is_empty() {
            query.push(" AND status=").push_bind(status);
        }
        if valid_phone(keyword) {
            query.push(" AND phone=").push_bind(keyword);
        } else if !keyword.is_empty() {
            query
                .push(" AND (nickname LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!' OR openid LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!' OR unionid LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!' OR phone LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!')");
        }
    }
    let total = count.build_query_scalar().fetch_one(db).await?;
    let mut items = rows
        .push(" ORDER BY last_login_at DESC,id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(User::read)
        .fetch_all(db)
        .await?;
    decorate(db, &mut items).await?;
    Ok((items.into_iter().map(|(_, user)| user).collect(), total))
}

async fn decorate(db: &MySqlPool, users: &mut [(u64, User)]) -> Result<(), sqlx::Error> {
    if users.is_empty() {
        return Ok(());
    }
    let mut wallet = QueryBuilder::<MySql>::new(
        "SELECT user_id,balance_cents,frozen_cents FROM wallet_account WHERE deleted_at IS NULL AND user_id IN (",
    );
    let mut orders = QueryBuilder::<MySql>::new(
        "SELECT user_id,COUNT(*),CAST(COALESCE(SUM(total_cents),0) AS CHAR),MAX(created_at)
         FROM charge_order WHERE deleted_at IS NULL AND user_id IN (",
    );
    for query in [&mut wallet, &mut orders] {
        let mut ids = query.separated(",");
        for (id, _) in users.iter() {
            ids.push_bind(*id);
        }
        query.push(")");
    }
    let wallets: Vec<(u64, i64, i64)> = wallet.build_query_as().fetch_all(db).await?;
    let orders: Vec<(u64, i64, String, PrimitiveDateTime)> = orders
        .push(" GROUP BY user_id")
        .build_query_as()
        .fetch_all(db)
        .await?;
    let wallets: HashMap<_, _> = wallets
        .into_iter()
        .map(|(id, balance, frozen)| (id, (balance, frozen)))
        .collect();
    let orders: HashMap<_, _> = orders
        .into_iter()
        .map(|(id, count, total, last)| (id, (count, total, last)))
        .collect();
    for (id, user) in users {
        if let Some(&(balance, frozen)) = wallets.get(id) {
            user.balance_cents = balance;
            user.frozen_cents = frozen;
        }
        if let Some((count, total, last)) = orders.get(id) {
            user.order_count = *count;
            user.total_cents = total
                .parse()
                .map_err(|error| sqlx::Error::Decode(Box::new(error)))?;
            // 用户档案的汇总时间沿用 Go RFC3339 秒精度。
            user.last_order_at = Some(
                last.assume_utc()
                    .replace_nanosecond(0)
                    .expect("零为合法纳秒"),
            );
        }
    }
    Ok(())
}

#[derive(Serialize)]
pub(super) struct Detail {
    #[serde(flatten)]
    user: User,
    wallet_status: String,
    recent_orders: Vec<Order>,
    coupon_granted: i64,
    coupon_unused: i64,
    fault_reports: i64,
}

#[derive(Serialize)]
struct Order {
    order_id: u64,
    order_no: String,
    device_id: String,
    station_id: Option<u64>,
    status: String,
    business_status: String,
    payment_status: String,
    total_cents: Option<i64>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    started_at: Option<OffsetDateTime>,
}

pub(super) async fn detail(db: &MySqlPool, user: u64) -> Result<Detail, sqlx::Error> {
    let mut selected = QueryBuilder::<MySql>::new(USER);
    let mut found = [selected
        .push(" WHERE id=")
        .push_bind(user)
        .push(" AND deleted_at IS NULL")
        .build()
        .try_map(User::read)
        .fetch_one(db)
        .await?];
    decorate(db, &mut found).await?;
    let [(_, record)] = found;
    let wallet_status: Option<String> = sqlx::query_scalar(
        "SELECT CAST(status AS CHAR) FROM wallet_account WHERE user_id=? AND deleted_at IS NULL LIMIT 1",
    ).bind(user).fetch_optional(db).await?;
    let orders = sqlx::query(
        "SELECT c.id,c.order_no,c.device_id,i.station_id,CAST(c.status AS CHAR) AS status,
         CAST(c.business_status AS CHAR) AS business_status,CAST(c.payment_status AS CHAR) AS payment_status,
         c.total_cents,c.created_at,c.started_at FROM charge_order c
         LEFT JOIN charge_payment_intent i ON i.charge_order_id=c.id
         WHERE c.user_id=? AND c.deleted_at IS NULL ORDER BY c.id DESC LIMIT 20",
    ).bind(user).try_map(|row| Ok(Order {
        order_id: row.try_get("id")?,
        order_no: row.try_get("order_no")?,
        device_id: row.try_get("device_id")?,
        station_id: row.try_get("station_id")?,
        status: row.try_get("status")?,
        business_status: row.try_get("business_status")?,
        payment_status: row.try_get("payment_status")?,
        total_cents: row.try_get("total_cents")?,
        created_at: timestamp(&row, "created_at")?,
        started_at: optional_timestamp(&row, "started_at")?,
    })).fetch_all(db).await?;
    let (coupon_granted, coupon_unused, fault_reports) = sqlx::query_as(
        "SELECT (SELECT COUNT(*) FROM coupon_grant WHERE user_id=? AND deleted_at IS NULL),
         (SELECT COUNT(*) FROM coupon_grant WHERE user_id=? AND deleted_at IS NULL AND status='unused'),
         (SELECT COUNT(*) FROM device_fault_report WHERE user_id=? AND deleted_at IS NULL)",
    ).bind(user).bind(user).bind(user).fetch_one(db).await?;
    Ok(Detail {
        user: record,
        wallet_status: wallet_status.unwrap_or_default(),
        recent_orders: orders,
        coupon_granted,
        coupon_unused,
        fault_reports,
    })
}

#[derive(Serialize)]
pub(super) struct Recharge {
    payment_order_id: u64,
    order_no: String,
    user_id: String,
    biz_type: String,
    pay_method: String,
    status: String,
    payment_status: String,
    total_cents: i64,
    paid_cents: i64,
    refunded_cents: i64,
    #[serde(with = "time::serde::rfc3339::option")]
    paid_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    charge_order_id: Option<u64>,
    charge_order_no: Option<String>,
}

pub(super) async fn recharges(
    db: &MySqlPool,
    user: u64,
    page: &Page,
) -> Result<(Vec<Recharge>, i64), sqlx::Error> {
    sqlx::query_scalar::<_, u64>("SELECT id FROM `user` WHERE id=? AND deleted_at IS NULL")
        .bind(user)
        .fetch_one(db)
        .await?;
    let total = sqlx::query_scalar(
        "SELECT COUNT(*) FROM payment_order WHERE deleted_at IS NULL AND biz_type='wallet_recharge' AND user_id=?",
    ).bind(user).fetch_one(db).await?;
    let user_id = user.to_string();
    let items = sqlx::query(
        "SELECT id,order_no,CAST(biz_type AS CHAR) AS biz_type,CAST(pay_method AS CHAR) AS pay_method,
         CAST(status AS CHAR) AS status,
         CASE WHEN paid_cents>0 AND refunded_cents>=paid_cents THEN 'refunded'
              WHEN refunded_cents>0 THEN 'partial_refunded'
              WHEN paid_cents>0 OR status IN ('paid','partial_refunded','refunded') THEN 'paid'
              ELSE 'pending' END AS payment_status,total_cents,paid_cents,refunded_cents,paid_at,created_at
         FROM payment_order WHERE deleted_at IS NULL AND biz_type='wallet_recharge' AND user_id=?
         ORDER BY created_at DESC,id DESC LIMIT ? OFFSET ?",
    ).bind(user).bind(page.size).bind(page.offset()).try_map(|row| Ok(Recharge {
        payment_order_id: row.try_get("id")?,
        order_no: row.try_get("order_no")?,
        user_id: user_id.clone(),
        biz_type: row.try_get("biz_type")?,
        pay_method: row.try_get("pay_method")?,
        status: row.try_get("status")?,
        payment_status: row.try_get("payment_status")?,
        total_cents: row.try_get("total_cents")?,
        paid_cents: row.try_get("paid_cents")?,
        refunded_cents: row.try_get("refunded_cents")?,
        paid_at: optional_timestamp(&row, "paid_at")?,
        created_at: timestamp(&row, "created_at")?,
        charge_order_id: None,
        charge_order_no: None,
    })).fetch_all(db).await?;
    Ok((items, total))
}

fn timestamp(row: &MySqlRow, column: &str) -> Result<OffsetDateTime, sqlx::Error> {
    Ok(row.try_get::<PrimitiveDateTime, _>(column)?.assume_utc())
}

fn optional_timestamp(row: &MySqlRow, column: &str) -> Result<Option<OffsetDateTime>, sqlx::Error> {
    Ok(row
        .try_get::<Option<PrimitiveDateTime>, _>(column)?
        .map(PrimitiveDateTime::assume_utc))
}
