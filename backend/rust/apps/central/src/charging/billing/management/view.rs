//! 计量复核工单、原始快照和对应历史。

use std::collections::HashMap;

use serde::Serialize;
use serde_json::Value;
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime};

use crate::paging::{Page, like_pattern};

const REVIEW:&str = "SELECT id,request_id,charge_order_id,original_json,corrected_json,reason,
 CAST(status AS CHAR) AS status,first_reviewer_id,second_reviewer_id,reject_reason,created_at,reviewed_at
 FROM charge_meter_review";

#[derive(Serialize)]
pub(crate) struct Review {
    pub id: u64,
    request_id: String,
    pub(super) charge_order_id: u64,
    pub(super) original: Value,
    pub(super) corrected: Value,
    pub(super) reason: String,
    pub(super) status: String,
    pub(super) first_reviewer_id: u64,
    pub(super) second_reviewer_id: Option<u64>,
    pub(super) reject_reason: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    reviewed_at: Option<OffsetDateTime>,
}

fn decode(row: MySqlRow) -> Result<Review, sqlx::Error> {
    Ok(Review {
        id: row.try_get("id")?,
        request_id: row.try_get("request_id")?,
        charge_order_id: row.try_get("charge_order_id")?,
        original: row.try_get::<Json<Value>, _>("original_json")?.0,
        corrected: row.try_get::<Json<Value>, _>("corrected_json")?.0,
        reason: row.try_get("reason")?,
        status: row.try_get("status")?,
        first_reviewer_id: row.try_get("first_reviewer_id")?,
        second_reviewer_id: row.try_get("second_reviewer_id")?,
        reject_reason: row.try_get("reject_reason")?,
        created_at: row
            .try_get::<PrimitiveDateTime, _>("created_at")?
            .assume_utc(),
        reviewed_at: row
            .try_get::<Option<PrimitiveDateTime>, _>("reviewed_at")?
            .map(PrimitiveDateTime::assume_utc),
    })
}

pub(super) async fn lock_review(
    tx: &mut Transaction<'_, MySql>,
    order: u64,
    id: u64,
) -> Result<Review, sqlx::Error> {
    QueryBuilder::<MySql>::new(REVIEW)
        .push(" WHERE id=")
        .push_bind(id)
        .push(" AND charge_order_id=")
        .push_bind(order)
        .push(" FOR UPDATE")
        .build()
        .try_map(decode)
        .fetch_one(&mut **tx)
        .await
}

pub(super) async fn lock_request(
    tx: &mut Transaction<'_, MySql>,
    request: &str,
) -> Result<Option<Review>, sqlx::Error> {
    QueryBuilder::<MySql>::new(REVIEW)
        .push(" WHERE request_id=")
        .push_bind(request)
        .push(" FOR UPDATE")
        .build()
        .try_map(decode)
        .fetch_optional(&mut **tx)
        .await
}

#[derive(Serialize)]
pub(crate) struct Job {
    charge_order_id: u64,
    order_no: String,
    reason: String,
    status: String,
    source: Option<Value>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    reviews: Vec<Review>,
}

pub(crate) async fn list(
    db: &MySqlPool,
    page: &Page,
    status: &str,
    keyword: &str,
) -> Result<(Vec<Job>, i64), sqlx::Error> {
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*) FROM manual_fee_review");
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT charge_order_id,order_no,reason,CAST(status AS CHAR) AS status,source_json,created_at FROM manual_fee_review",
    );
    let pattern = like_pattern(keyword);
    for query in [&mut count, &mut query] {
        query.push(" WHERE 1=1");
        if !status.is_empty() {
            query.push(" AND status=").push_bind(status);
        }
        if !keyword.is_empty() {
            query
                .push(" AND order_no LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!'");
        }
    }
    let total = count.build_query_scalar().fetch_one(db).await?;
    let mut rows = query
        .push(" ORDER BY id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(|row| {
            let mut source = row
                .try_get::<Option<Json<Value>>, _>("source_json")?
                .map(|raw| raw.0);
            if let Some(Value::Object(item)) = &mut source
                && let Some(id) = item.get("user_id").and_then(Value::as_u64)
            {
                item.insert("user_id".into(), Value::String(id.to_string()));
            }
            Ok(Job {
                charge_order_id: row.try_get("charge_order_id")?,
                order_no: row.try_get("order_no")?,
                reason: row.try_get("reason")?,
                status: row.try_get("status")?,
                source,
                created_at: row
                    .try_get::<PrimitiveDateTime, _>("created_at")?
                    .assume_utc(),
                reviews: Vec::new(),
            })
        })
        .fetch_all(db)
        .await?;
    if rows.is_empty() {
        return Ok((rows, total));
    }
    let mut reviews = QueryBuilder::<MySql>::new(REVIEW);
    let mut ids = reviews.push(" WHERE charge_order_id IN (").separated(",");
    for row in &rows {
        ids.push_bind(row.charge_order_id);
    }
    let reviews = reviews
        .push(") ORDER BY id DESC")
        .build()
        .try_map(decode)
        .fetch_all(db)
        .await?;
    let mut by_order: HashMap<u64, Vec<Review>> = HashMap::new();
    for review in reviews {
        by_order
            .entry(review.charge_order_id)
            .or_default()
            .push(review);
    }
    for row in &mut rows {
        row.reviews = by_order.remove(&row.charge_order_id).unwrap_or_default();
    }
    Ok((rows, total))
}
