//! 已授权订单的计费、冻结方案、卡操作和资金摘要。

use axum::{
    Extension,
    extract::{Path, State, rejection::PathRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, bad_request, respond};
use serde::Serialize;
use serde_json::Value;
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime};

use super::orders::{ORDER_SUMMARY, Summary, order_failure, read_fees};
use super::{Service, error, require};
use crate::charging::pricing::Presentation;

pub(super) struct Order {
    pub id: u64,
    pub summary: Summary,
    pub charged_kwh: Option<String>,
    charged_seconds: Option<u32>,
    discount_cents: i64,
    payment_id: Option<u64>,
}

pub(super) enum OwnedError {
    Invalid,
    Missing,
    Storage(sqlx::Error),
}

impl OwnedError {
    pub(super) fn response(self, id: &RequestId) -> Response {
        match self {
            Self::Invalid => bad_request(id, "订单号无效", &[]),
            Self::Missing => error(id, StatusCode::NOT_FOUND, 1004, "充电订单不存在"),
            Self::Storage(cause) => order_failure(id, cause),
        }
    }
}

#[derive(Serialize)]
pub(super) struct View<'a> {
    #[serde(flatten)]
    summary: &'a Summary,
    pub charged_kwh: Option<Value>,
    charged_seconds: Option<u32>,
    discount_cents: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    electric_cents: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    service_cents: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    total_cents: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    shortfall_cents: Option<i64>,
    #[serde(flatten)]
    presentation: Presentation,
    billing_status: String,
    card_operations: Vec<CardOperation>,
    start_confirmation_pending: bool,
    billing_cutoff: Cutoff,
    #[serde(skip_serializing_if = "Option::is_none")]
    payment: Option<Payment>,
    #[serde(skip_serializing_if = "Option::is_none")]
    refunds: Option<Vec<Refund>>,
}

#[derive(Serialize)]
struct Cutoff {
    #[serde(with = "time::serde::rfc3339::option")]
    cutoff_at: Option<OffsetDateTime>,
    reason: String,
}

#[derive(Serialize)]
struct CardOperation {
    operation_id: String,
    device_id: String,
    event_id: String,
    charge_order_id: u64,
    card_id: u64,
    kind: String,
    price_cents: i64,
    minutes: u16,
    status: String,
}

#[derive(Serialize)]
struct Payment {
    order_no: String,
    total_cents: i64,
    paid_cents: i64,
    refunded_cents: i64,
    status: String,
}

#[derive(Serialize)]
struct Refund {
    refund_no: String,
    refund_cents: i64,
    status: String,
    reason: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
}

pub(super) async fn detail(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let path = path.ok().map(|Path(value)| value).unwrap_or_default();
    let order = match owned(&service.db, user, &path).await {
        Ok(row) => row,
        Err(cause) => return cause.response(&id),
    };
    let mut view = match base_view(&service.db, &order).await {
        Ok(view) => view,
        Err((message, cause)) => return unavailable(&id, message, cause),
    };
    if let Some(payment) = order.payment_id {
        match payment_for(&service.db, payment, user).await {
            Ok(payment) => view.payment = payment,
            Err(cause) => return unavailable(&id, "支付记录暂时无法读取", cause),
        }
    }
    match refunds_for(&service.db, order.id, user).await {
        Ok(refunds) => view.refunds = Some(refunds),
        Err(cause) => return unavailable(&id, "退款记录暂时无法读取", cause),
    }
    respond(&id, StatusCode::OK, 0, "ok", view)
}

pub(super) async fn base_view<'a>(
    db: &MySqlPool,
    order: &'a Order,
) -> Result<View<'a>, (&'static str, sqlx::Error)> {
    let fee = read_fees(db, std::iter::once(order.id))
        .await
        .map_err(|cause| ("费用暂时无法读取", cause))?
        .remove(&order.id);
    let (presentation, billing_status, cutoff, card_operations) = frozen(db, order.id)
        .await
        .map_err(|cause| ("订单方案及确认状态暂不可读取", cause))?;
    Ok(View {
        summary: &order.summary,
        charged_kwh: order.charged_kwh.clone().map(Value::String),
        charged_seconds: order.charged_seconds,
        discount_cents: order.discount_cents,
        electric_cents: fee.as_ref().map(|f| f.electric_cents.unwrap_or_default()),
        service_cents: fee.as_ref().map(|f| f.service_cents.unwrap_or_default()),
        total_cents: fee.as_ref().map(|f| f.total_cents.unwrap_or_default()),
        shortfall_cents: fee.map(|f| f.shortfall_cents),
        presentation,
        billing_status,
        card_operations,
        start_confirmation_pending: order.summary.business_status == "pending_start",
        billing_cutoff: cutoff,
        payment: None,
        refunds: None,
    })
}

pub(super) async fn owned(db: &MySqlPool, user: u64, raw: &str) -> Result<Order, OwnedError> {
    let number = raw.trim();
    if !(1..=64).contains(&number.len()) {
        return Err(OwnedError::Invalid);
    }
    QueryBuilder::<MySql>::new("SELECT ")
        .push(ORDER_SUMMARY)
        .push(", c.id, CAST(c.charged_kwh AS CHAR) AS charged_kwh, c.charged_seconds, c.discount_cents, c.payment_order_id")
        .push(" FROM charge_order c WHERE c.deleted_at IS NULL AND c.user_id = ")
        .push_bind(user)
        .push(" AND c.order_no = ")
        .push_bind(number)
        .push(" LIMIT 1")
        .build()
        .try_map(|row: MySqlRow| Ok(Order {
            id: row.try_get("id")?,
            summary: Summary::from_row(&row)?,
            charged_kwh: row.try_get("charged_kwh")?,
            charged_seconds: row.try_get("charged_seconds")?,
            discount_cents: row.try_get("discount_cents")?,
            payment_id: row.try_get("payment_order_id")?,
        }))
        .fetch_optional(db)
        .await
        .map_err(OwnedError::Storage)?
        .ok_or(OwnedError::Missing)
}

async fn frozen(
    db: &MySqlPool,
    id: u64,
) -> Result<(Presentation, String, Cutoff, Vec<CardOperation>), sqlx::Error> {
    let row = sqlx::query(
        "SELECT p.pricing_snapshot, CAST(j.status AS CHAR) AS billing_status, c.cutoff_at, c.reason
         FROM (SELECT CAST(? AS UNSIGNED) AS id) order_id
         LEFT JOIN charge_order_pricing p ON p.charge_order_id = order_id.id
         LEFT JOIN charge_billing_job j ON j.charge_order_id = order_id.id
         LEFT JOIN charge_billing_cutoff c ON c.charge_order_id = order_id.id",
    )
    .bind(id)
    .fetch_one(db)
    .await?;
    let snapshot: Option<Json<Value>> = row.try_get("pricing_snapshot")?;
    let presentation = snapshot
        .map(|Json(value)| Presentation::from_snapshot(value))
        .unwrap_or_default();
    let status: Option<String> = row.try_get("billing_status")?;
    let cutoff_at: Option<PrimitiveDateTime> = row.try_get("cutoff_at")?;
    let reason: Option<String> = row.try_get("reason")?;
    let cutoff = Cutoff {
        cutoff_at: cutoff_at.map(PrimitiveDateTime::assume_utc),
        reason: reason.unwrap_or_default(),
    };
    let operations = sqlx::query(
        "SELECT operation_id, device_id, event_id, charge_order_id, card_id, price_cents, minutes,
                CAST(kind AS CHAR) AS kind, CAST(status AS CHAR) AS status
         FROM card_operation WHERE charge_order_id = ? ORDER BY created_at",
    )
    .bind(id)
    .try_map(|row: MySqlRow| {
        Ok(CardOperation {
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
    })
    .fetch_all(db)
    .await?;
    Ok((presentation, status.unwrap_or_default(), cutoff, operations))
}

async fn payment_for(db: &MySqlPool, id: u64, user: u64) -> Result<Option<Payment>, sqlx::Error> {
    sqlx::query(
        "SELECT order_no, total_cents, paid_cents, refunded_cents, CAST(status AS CHAR) AS status
         FROM payment_order WHERE id = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1",
    )
    .bind(id)
    .bind(user)
    .try_map(|row: MySqlRow| {
        Ok(Payment {
            order_no: row.try_get("order_no")?,
            total_cents: row.try_get("total_cents")?,
            paid_cents: row.try_get("paid_cents")?,
            refunded_cents: row.try_get("refunded_cents")?,
            status: row.try_get("status")?,
        })
    })
    .fetch_optional(db)
    .await
}

async fn refunds_for(db: &MySqlPool, order: u64, user: u64) -> Result<Vec<Refund>, sqlx::Error> {
    sqlx::query(
        "SELECT refund_no, refund_cents, CAST(status AS CHAR) AS status, reason, created_at
         FROM refund_record WHERE biz_type = 'charge' AND biz_id = ? AND user_id = ? AND deleted_at IS NULL ORDER BY id DESC",
    )
    .bind(order)
    .bind(user)
    .try_map(|row: MySqlRow| Ok(Refund {
        refund_no: row.try_get("refund_no")?,
        refund_cents: row.try_get("refund_cents")?,
        status: row.try_get("status")?,
        reason: row.try_get("reason")?,
        created_at: row.try_get::<PrimitiveDateTime, _>("created_at")?.assume_utc(),
    }))
    .fetch_all(db)
    .await
}

pub(super) fn unavailable(id: &RequestId, message: &str, cause: sqlx::Error) -> Response {
    tracing::warn!(%cause, "读取订单详情字段失败");
    error(id, StatusCode::SERVICE_UNAVAILABLE, 5003, message)
}
