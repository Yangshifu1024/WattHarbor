//! 当前用户可用券和持有券的状态展示。

use axum::{
    Extension,
    extract::{RawQuery, State},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, bad_request, respond};
use serde::Serialize;
use serde_json::json;
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow};
use time::{OffsetDateTime, PrimitiveDateTime};

use super::{Service, error, require};
use crate::paging;

const ACTIVE_COUPONS: &str = " FROM coupon_grant g
    JOIN coupon c ON c.id = g.coupon_id AND c.deleted_at IS NULL AND c.status = 'active'
    WHERE g.deleted_at IS NULL AND g.user_id = ";

#[derive(Serialize)]
struct Available {
    coupon_id: u64,
    name: String,
    grant_id: u64,
    discount_type: String,
    min_charge_cents: i64,
    #[serde(with = "time::serde::rfc3339")]
    expires_at: OffsetDateTime,
}

#[derive(Serialize)]
struct Owned {
    #[serde(flatten)]
    available: Available,
    discount_value_cents: Option<i64>,
    discount_percent: Option<f64>,
    status: String,
    #[serde(with = "time::serde::rfc3339")]
    expired_at: OffsetDateTime,
    usable: bool,
}

struct Filter<'a> {
    user: u64,
    status: &'a str,
    usable: bool,
    now: PrimitiveDateTime,
}

pub(super) async fn available(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT g.coupon_id, c.name, g.id AS grant_id, CAST(c.discount_type AS CHAR) AS discount_type,
         c.min_charge_cents, g.expired_at",
    );
    query.push(ACTIVE_COUPONS).push_bind(user).push(
        " AND g.status = 'unused' AND g.expired_at > UTC_TIMESTAMP(3) ORDER BY g.expired_at, g.id",
    );
    match query
        .build()
        .try_map(|row: MySqlRow| read_available(&row))
        .fetch_all(&service.db)
        .await
    {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", json!({"items": items})),
        Err(cause) => failed(&id, cause),
    }
}

pub(super) async fn owned(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read(raw, 20) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message, &[]),
    };
    let status = paging::query(raw, "status");
    let status = status.as_deref().unwrap_or_default();
    if !matches!(status, "" | "unused" | "used" | "expired") {
        return bad_request(&id, "优惠券状态无效", &[]);
    }
    let now = OffsetDateTime::now_utc();
    let filter = Filter {
        user,
        now: PrimitiveDateTime::new(now.date(), now.time()),
        status,
        usable: paging::query(raw, "only_usable").as_deref() == Some("true"),
    };
    match filtered(&service.db, &filter, &page).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items": items, "count": total, "total": total, "page": page.number, "page_size": page.size,
            }),
        ),
        Err(cause) => failed(&id, cause),
    }
}

async fn filtered(
    db: &MySqlPool,
    filter: &Filter<'_>,
    page: &paging::Page,
) -> Result<(Vec<Owned>, i64), sqlx::Error> {
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    filter.push(&mut count);
    let total = count.build_query_scalar::<i64>().fetch_one(db).await?;
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT g.coupon_id, c.name, g.id AS grant_id, CAST(c.discount_type AS CHAR) AS discount_type,
         c.min_charge_cents, g.expired_at, CAST(g.status AS CHAR) AS stored_status,
         c.discount_value_cents, CAST(c.discount_percent * 100 AS SIGNED) AS discount_bp",
    );
    filter.push(&mut query);
    query
        .push(" ORDER BY g.status, g.expired_at, g.id LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset());
    let items = query
        .build()
        .try_map(|row: MySqlRow| {
            let available = read_available(&row)?;
            let mut status: String = row.try_get("stored_status")?;
            if matches!(status.as_str(), "unused" | "reserved")
                && available.expires_at <= filter.now.assume_utc()
            {
                status = "expired".into();
            }
            Ok(Owned {
                discount_value_cents: row.try_get("discount_value_cents")?,
                discount_percent: row
                    .try_get::<Option<i64>, _>("discount_bp")?
                    .map(|rate| rate as f64 / 100.0),
                usable: status == "unused",
                status,
                expired_at: available.expires_at,
                available,
            })
        })
        .fetch_all(db)
        .await?;
    Ok((items, total))
}

impl Filter<'_> {
    fn push(&self, query: &mut QueryBuilder<MySql>) {
        query.push(ACTIVE_COUPONS).push_bind(self.user);
        if !self.status.is_empty() {
            query
                .push(" AND (CASE WHEN g.status IN ('unused', 'reserved') AND g.expired_at <= ")
                .push_bind(self.now)
                .push(" THEN 'expired' WHEN g.status = 'reserved' THEN 'unused' ELSE CAST(g.status AS CHAR) END) = ")
                .push_bind(self.status);
        }
        if self.usable {
            query
                .push(" AND g.status = 'unused' AND g.expired_at > ")
                .push_bind(self.now);
        }
    }
}

fn read_available(row: &MySqlRow) -> Result<Available, sqlx::Error> {
    Ok(Available {
        coupon_id: row.try_get("coupon_id")?,
        name: row.try_get("name")?,
        grant_id: row.try_get("grant_id")?,
        discount_type: row.try_get("discount_type")?,
        min_charge_cents: row.try_get("min_charge_cents")?,
        expires_at: row
            .try_get::<PrimitiveDateTime, _>("expired_at")?
            .assume_utc(),
    })
}

fn failed(id: &RequestId, cause: sqlx::Error) -> Response {
    tracing::warn!(%cause, "用户优惠券查询失败");
    error(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "优惠券暂时无法读取",
    )
}
