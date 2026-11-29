//! 钱包退款页面以渠道分笔、审核和冻结关联确定展示状态。

use std::collections::HashMap;

use axum::{
    Extension,
    extract::{RawQuery, State},
    http::HeaderMap,
    response::Response,
};
use backend_infra::http::{RequestId, bad_request};
use serde::Serialize;
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow};
use time::{OffsetDateTime, PrimitiveDateTime};

use super::{READ_FAILED, failed, list};
use crate::user::{Service, paging, require};

#[derive(Serialize)]
struct Refund {
    request_id: String,
    amount_cents: i64,
    refunded_cents: i64,
    status: &'static str,
    reason: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    refund_orders: Vec<RefundOrder>,
    #[serde(skip_serializing_if = "Option::is_none")]
    review: Option<Review>,
}

#[derive(Serialize)]
struct RefundOrder {
    refund_no: String,
    refund_cents: i64,
    status: String,
    failure_reason: Option<String>,
    #[serde(with = "time::serde::rfc3339::option")]
    completed_at: Option<OffsetDateTime>,
}

#[derive(Serialize)]
struct Review {
    approved: bool,
    comment: String,
    actor_id: u64,
}

pub(in crate::user) async fn refunds(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let page = match paging::read(raw.as_deref().unwrap_or_default(), 20) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message, &[]),
    };
    match load(&service.db, user, &page).await {
        Ok((total, items)) => list(&id, Some(user), page, total, items),
        Err(cause) => failed(&id, READ_FAILED, cause),
    }
}

async fn load(
    db: &MySqlPool,
    user: u64,
    page: &paging::Page,
) -> Result<(i64, Vec<Refund>), sqlx::Error> {
    let total = sqlx::query_scalar("SELECT COUNT(*) FROM wallet_refund_request WHERE user_id = ?")
        .bind(user)
        .fetch_one(db)
        .await?;
    let mut rows = sqlx::query(
        "SELECT r.request_id, r.amount_cents, r.reason, r.created_at, v.approved, v.comment, v.actor_id,
                f.freeze_id
         FROM wallet_refund_request r
         LEFT JOIN wallet_risk_freeze_link f ON f.request_id = r.request_id
         LEFT JOIN wallet_risk_review v ON v.request_id = r.request_id
         WHERE r.user_id = ? ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?",
    )
    .bind(user)
    .bind(page.size)
    .bind(page.offset())
    .try_map(|row: MySqlRow| {
        let review = match row.try_get::<Option<bool>, _>("approved")? {
            Some(approved) => Some(Review {
                approved,
                comment: row.try_get("comment")?,
                actor_id: row.try_get("actor_id")?,
            }),
            None => None,
        };
        let frozen = row.try_get::<Option<u64>, _>("freeze_id")?.is_some();
        Ok((frozen, Refund {
            request_id: row.try_get("request_id")?,
            amount_cents: row.try_get("amount_cents")?,
            refunded_cents: 0,
            status: "pending",
            reason: row.try_get("reason")?,
            created_at: row.try_get::<PrimitiveDateTime, _>("created_at")?.assume_utc(),
            refund_orders: Vec::new(),
            review,
        }))
    })
    .fetch_all(db)
    .await?;
    if !rows.is_empty() {
        let mut parts = fetch_parts(
            db,
            user,
            rows.iter().map(|(_, row)| row.request_id.as_str()),
        )
        .await?;
        for (frozen, row) in &mut rows {
            row.refund_orders = parts.remove(&row.request_id).unwrap_or_default();
            row.status = outcome(row, *frozen);
        }
    }
    Ok((total, rows.into_iter().map(|(_, row)| row).collect()))
}

fn outcome(refund: &mut Refund, frozen: bool) -> &'static str {
    let mut status = "pending";
    for part in &refund.refund_orders {
        match part.status.as_str() {
            "success" => {
                refund.refunded_cents = refund.refunded_cents.saturating_add(part.refund_cents)
            }
            "failed" | "needs_review" => status = "needs_review",
            "processing" if status != "needs_review" => status = "processing",
            _ => {}
        }
    }
    if frozen && refund.review.is_none() {
        "manual_review"
    } else if refund
        .review
        .as_ref()
        .is_some_and(|review| !review.approved)
    {
        "rejected"
    } else if refund.refunded_cents == refund.amount_cents {
        "success"
    } else {
        status
    }
}

async fn fetch_parts<'a>(
    db: &MySqlPool,
    user: u64,
    requests: impl Iterator<Item = &'a str>,
) -> Result<HashMap<String, Vec<RefundOrder>>, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT p.request_id, r.refund_no, r.refund_cents, CAST(r.status AS CHAR) AS status, r.failure_reason, r.completed_at
         FROM wallet_refund_part p JOIN refund_record r ON r.id = p.refund_record_id WHERE r.user_id = ",
    );
    query.push_bind(user).push(" AND p.request_id IN (");
    let mut list = query.separated(", ");
    for request in requests {
        list.push_bind(request);
    }
    list.push_unseparated(")");
    let parts = query
        .push(" ORDER BY r.id")
        .build()
        .try_map(|row: MySqlRow| {
            Ok((
                row.try_get::<String, _>("request_id")?,
                RefundOrder {
                    refund_no: row.try_get("refund_no")?,
                    refund_cents: row.try_get("refund_cents")?,
                    status: row.try_get("status")?,
                    failure_reason: row.try_get("failure_reason")?,
                    completed_at: row
                        .try_get::<Option<PrimitiveDateTime>, _>("completed_at")?
                        .map(PrimitiveDateTime::assume_utc),
                },
            ))
        })
        .fetch_all(db)
        .await?;
    let mut output: HashMap<String, Vec<RefundOrder>> = HashMap::new();
    for (request, part) in parts {
        output.entry(request).or_default().push(part);
    }
    Ok(output)
}
