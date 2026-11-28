//! 退款全局队列和单个充电订单的只读退款记录。

use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow};
use time::{Date, OffsetDateTime, PrimitiveDateTime};

use crate::paging::Page;

pub(crate) async fn list(
    db: &MySqlPool,
    page: &Page,
    status: &str,
    number: &str,
) -> Result<(Vec<Value>, i64), sqlx::Error> {
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT r.id,r.refund_no,r.payment_order_id,r.user_id,CAST(r.biz_type AS CHAR) AS biz_type,
         r.biz_id,r.refund_cents,r.reason,CAST(r.status AS CHAR) AS status,r.retry_count,r.wechat_refund_id,
         r.claimed_by,r.claimed_at,r.completed_at,r.failure_reason,r.created_month,r.updated_at,r.deleted_at,
         r.deleted_by,CAST(r.execution_policy AS CHAR) AS execution_policy,r.next_attempt_at,
         v.refund_record_id,CAST(v.snapshot_json AS CHAR) AS snapshot_json,v.first_signer,v.first_comment,
         v.second_signer,v.second_comment,v.created_at,v.approved_at",
    );
    for query in [&mut count, &mut query] {
        query.push(" FROM refund_record r LEFT JOIN refund_review v ON v.refund_record_id=r.id WHERE r.deleted_at IS NULL");
        if !status.is_empty() {
            query.push(" AND r.status=").push_bind(status);
        }
        if !number.is_empty() {
            query.push(" AND r.refund_no=").push_bind(number);
        }
    }
    let total = count.build_query_scalar().fetch_one(db).await?;
    let rows = query
        .push(" ORDER BY r.id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(read)
        .fetch_all(db)
        .await?;
    Ok((rows, total))
}

fn read(row: MySqlRow) -> Result<Value, sqlx::Error> {
    Ok(json!({
        "id": row.try_get::<u64,_>("id")?,
        "refund_no": row.try_get::<String,_>("refund_no")?,
        "payment_order_id": row.try_get::<u64,_>("payment_order_id")?,
        "user_id": row.try_get::<u64,_>("user_id")?,
        "biz_type": row.try_get::<String,_>("biz_type")?,
        "biz_id": row.try_get::<u64,_>("biz_id")?,
        "refund_cents": row.try_get::<i64,_>("refund_cents")?,
        "reason": row.try_get::<Option<String>,_>("reason")?,
        "status": row.try_get::<String,_>("status")?,
        "retry_count": row.try_get::<u32,_>("retry_count")?,
        "wechat_refund_id": row.try_get::<Option<String>,_>("wechat_refund_id")?,
        "claimed_by": row.try_get::<Option<u64>,_>("claimed_by")?,
        "claimed_at": stamp(&row,"claimed_at")?,
        "completed_at": stamp(&row,"completed_at")?,
        "failure_reason": row.try_get::<Option<String>,_>("failure_reason")?,
        "created_month": formatted(row.try_get::<Date,_>("created_month")?.midnight().assume_utc())?,
        // 历史队列的 created_at 指审核记录的创建时间。未有审核时保持 null。
        "created_at": stamp(&row,"created_at")?,
        "updated_at": stamp(&row,"updated_at")?,
        "deleted_at": stamp(&row,"deleted_at")?,
        "deleted_by": row.try_get::<Option<u64>,_>("deleted_by")?,
        "execution_policy": row.try_get::<String,_>("execution_policy")?,
        "next_attempt_at": stamp(&row,"next_attempt_at")?,
        "refund_record_id": row.try_get::<Option<u64>,_>("refund_record_id")?,
        "snapshot_json": row.try_get::<Option<String>,_>("snapshot_json")?,
        "first_signer": row.try_get::<Option<u64>,_>("first_signer")?,
        "first_comment": row.try_get::<Option<String>,_>("first_comment")?,
        "second_signer": row.try_get::<Option<u64>,_>("second_signer")?,
        "second_comment": row.try_get::<Option<String>,_>("second_comment")?,
        "approved_at": stamp(&row,"approved_at")?,
    }))
}

pub(crate) async fn for_order(db: &MySqlPool, order: u64) -> Result<Vec<Value>, sqlx::Error> {
    sqlx::query_scalar::<_, u64>(
        "SELECT id FROM charge_order WHERE id=? AND deleted_at IS NULL LIMIT 1",
    )
    .bind(order)
    .fetch_one(db)
    .await?;
    sqlx::query(
        "SELECT refund_no,refund_cents,CAST(status AS CHAR) AS status,reason,created_at
         FROM refund_record WHERE biz_type='charge' AND biz_id=? AND deleted_at IS NULL ORDER BY id DESC",
    ).bind(order).try_map(|row| Ok(json!({
        "refund_no": row.try_get::<String,_>("refund_no")?,
        "refund_cents": row.try_get::<i64,_>("refund_cents")?,
        "status": row.try_get::<String,_>("status")?,
        "reason": row.try_get::<Option<String>,_>("reason")?,
        "created_at": stamp(&row,"created_at")?,
    }))).fetch_all(db).await
}

fn stamp(row: &MySqlRow, field: &str) -> Result<Option<String>, sqlx::Error> {
    row.try_get::<Option<PrimitiveDateTime>, _>(field)?
        .map(|at| formatted(at.assume_utc()))
        .transpose()
}

fn formatted(at: OffsetDateTime) -> Result<String, sqlx::Error> {
    at.format(&time::format_description::well_known::Rfc3339)
        .map_err(|cause| sqlx::Error::Decode(Box::new(cause)))
}
