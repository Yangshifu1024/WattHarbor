//! 用户订单列表，费用来自同一订单的结算回执。

use std::{borrow::Cow, collections::HashMap};

use axum::{
    Extension,
    extract::{RawQuery, State},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, bad_request, respond};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime};

use super::{Service, error, paging, require};

pub(super) const ORDER_SUMMARY: &str = "c.order_no, c.device_id, c.port_no, \
     CAST(c.business_status AS CHAR) AS business_status, \
     CAST(c.payment_status AS CHAR) AS payment_status, \
     CASE WHEN c.payment_order_id IS NOT NULL AND EXISTS ( \
       SELECT 1 FROM refund_record r WHERE r.payment_order_id = c.payment_order_id \
       AND r.status IN ('pending','processing') AND r.deleted_at IS NULL \
     ) THEN 'processing' \
     WHEN c.payment_status = 'refunded' THEN 'refunded' \
     WHEN c.payment_status = 'partial_refunded' THEN 'partial_refunded' \
     ELSE 'none' END AS refund_status, \
     c.started_at, c.ended_at";
const BUSINESS_STATES: [&str; 5] = [
    "pending_start",
    "charging",
    "completed",
    "failed",
    "cancelled",
];
const PAYMENT_STATES: [&str; 4] = ["pending", "paid", "refunded", "partial_refunded"];

#[derive(Serialize)]
pub(super) struct Summary {
    pub(super) order_no: String,
    pub(super) business_status: String,
    pub(super) payment_status: String,
    pub(super) refund_status: String,
    pub(super) device_id: String,
    pub(super) port_no: u8,
    #[serde(with = "time::serde::rfc3339::option")]
    pub(super) started_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    pub(super) ended_at: Option<OffsetDateTime>,
}

impl Summary {
    pub(super) fn from_row(row: &MySqlRow) -> Result<Self, sqlx::Error> {
        Ok(Self {
            order_no: row.try_get("order_no")?,
            business_status: row.try_get("business_status")?,
            payment_status: row.try_get("payment_status")?,
            refund_status: row.try_get("refund_status")?,
            device_id: row.try_get("device_id")?,
            port_no: row.try_get("port_no")?,
            started_at: row
                .try_get::<Option<PrimitiveDateTime>, _>("started_at")?
                .map(PrimitiveDateTime::assume_utc),
            ended_at: row
                .try_get::<Option<PrimitiveDateTime>, _>("ended_at")?
                .map(PrimitiveDateTime::assume_utc),
        })
    }
}

#[derive(Serialize)]
struct HistoryRow {
    order_id: u64,
    #[serde(flatten)]
    summary: Summary,
    charged_kwh: Option<String>,
    charged_seconds: Option<u32>,
    electric_cents: Option<i64>,
    service_cents: Option<i64>,
    total_cents: Option<i64>,
    discount_cents: i64,
}

#[derive(Default, Deserialize)]
pub(super) struct Fee {
    pub electric_cents: Option<i64>,
    pub service_cents: Option<i64>,
    pub total_cents: Option<i64>,
    #[serde(skip)]
    pub shortfall_cents: i64,
}

pub(super) async fn ongoing(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let result = QueryBuilder::<MySql>::new("SELECT ")
        .push(ORDER_SUMMARY)
        .push(" FROM charge_order c WHERE c.deleted_at IS NULL AND c.business_status IN ('pending_start','charging') AND c.user_id = ")
        .push_bind(user)
        .push(" ORDER BY c.id DESC LIMIT 1")
        .build()
        .try_map(|row: MySqlRow| Summary::from_row(&row))
        .fetch_optional(&service.db)
        .await;
    match result {
        Ok(Some(row)) => respond(&id, StatusCode::OK, 0, "ok", row),
        Ok(None) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"order_no":"","business_status":"","payment_status":"","refund_status":""}),
        ),
        Err(cause) => order_failure(&id, cause),
    }
}

pub(super) async fn history(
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
    let business = paging::query(raw, "business_status");
    let business = business
        .as_deref()
        .map(str::trim)
        .filter(|value| !value.is_empty());
    let payment = paging::query(raw, "payment_status");
    let payment = payment
        .as_deref()
        .map(str::trim)
        .filter(|value| !value.is_empty());
    if business.is_some_and(|value| !BUSINESS_STATES.contains(&value))
        || payment.is_some_and(|value| !PAYMENT_STATES.contains(&value))
    {
        return bad_request(&id, "订单状态无效", &[]);
    }
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    restrict(&mut count, user, business, payment);
    let total: i64 = match count.build_query_scalar().fetch_one(&service.db).await {
        Ok(total) => total,
        Err(cause) => return order_failure(&id, cause),
    };
    let mut query = QueryBuilder::<MySql>::new("SELECT ");
    query.push(ORDER_SUMMARY).push(
        ", c.id, CAST(c.charged_kwh AS CHAR) AS charged_kwh, c.charged_seconds, c.discount_cents",
    );
    restrict(&mut query, user, business, payment);
    let result = query
        .push(" ORDER BY c.id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(|row: MySqlRow| {
            Ok(HistoryRow {
                order_id: row.try_get("id")?,
                summary: Summary::from_row(&row)?,
                charged_kwh: row.try_get("charged_kwh")?,
                charged_seconds: row.try_get("charged_seconds")?,
                electric_cents: None,
                service_cents: None,
                total_cents: None,
                discount_cents: row.try_get("discount_cents")?,
            })
        })
        .fetch_all(&service.db)
        .await;
    let mut rows = match result {
        Ok(rows) => rows,
        Err(cause) => return order_failure(&id, cause),
    };
    if !rows.is_empty() {
        let ids = rows.iter().map(|row| row.order_id);
        let fees = match read_fees(&service.db, ids).await {
            Ok(fees) => fees,
            Err(cause) => {
                tracing::warn!(%cause, "读取订单费用回执失败");
                return error(
                    &id,
                    StatusCode::SERVICE_UNAVAILABLE,
                    5003,
                    "费用暂时无法读取",
                );
            }
        };
        for row in &mut rows {
            if let Some(fee) = fees.get(&row.order_id) {
                row.electric_cents = Some(fee.electric_cents.unwrap_or_default());
                row.service_cents = Some(fee.service_cents.unwrap_or_default());
                row.total_cents = Some(fee.total_cents.unwrap_or_default());
            }
        }
    }
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        json!({
            "items": rows, "total": total, "page": page.number, "page_size": page.size,
        }),
    )
}

fn restrict(
    query: &mut QueryBuilder<MySql>,
    user: u64,
    business: Option<&str>,
    payment: Option<&str>,
) {
    query
        .push(" FROM charge_order c WHERE c.deleted_at IS NULL AND c.user_id = ")
        .push_bind(user);
    if let Some(business) = business {
        query.push(" AND c.business_status = ").push_bind(business);
    }
    if let Some(payment) = payment {
        query.push(" AND c.payment_status = ").push_bind(payment);
    }
}

pub(super) async fn read_fees(
    db: &MySqlPool,
    ids: impl Iterator<Item = u64>,
) -> Result<HashMap<u64, Fee>, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT charge_order_id, result_json, shortfall_cents FROM charge_fee_receipt WHERE charge_order_id IN (",
    );
    let mut list = query.separated(", ");
    for id in ids {
        list.push_bind(id);
    }
    list.push_unseparated(")");
    let rows = query
        .build_query_as::<(u64, Json<Value>, i64)>()
        .fetch_all(db)
        .await?;
    Ok(rows
        .into_iter()
        .filter_map(|(id, Json(value), shortfall)| {
            let mut fee = if value.is_null() {
                Fee::default()
            } else {
                serde_json::from_value(value).ok()?
            };
            fee.shortfall_cents = shortfall;
            Some((id, fee))
        })
        .collect())
}

pub(super) fn order_failure(id: &RequestId, cause: sqlx::Error) -> Response {
    tracing::warn!(%cause, "读取用户订单失败");
    error(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "订单暂时无法读取",
    )
}

pub(super) fn query_order_number(raw: &str) -> Cow<'_, str> {
    paging::query(raw, "order_id")
        .filter(|value| !value.trim().is_empty())
        .or_else(|| paging::query(raw, "order_no"))
        .unwrap_or_default()
}
