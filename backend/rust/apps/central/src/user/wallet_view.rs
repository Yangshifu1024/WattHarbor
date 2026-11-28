//! 用户钱包的余额、流水、充值与退款查询。

mod refunds;

pub(super) use refunds::refunds;

use axum::{
    Extension,
    extract::{RawQuery, State},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, bad_request, respond};
use serde::Serialize;
use serde_json::json;
use sqlx::{MySql, QueryBuilder, Row, mysql::MySqlRow};
use time::{Date, OffsetDateTime, PrimitiveDateTime};

use super::{Service, error, paging, require};

const READ_FAILED: &str = "数据暂时无法保存，请稍后重试";

#[derive(Serialize)]
struct Transaction {
    id: u64,
    txn_no: String,
    user_id: u64,
    wallet_account_id: u64,
    direction: String,
    amount_cents: i64,
    balance_after_cents: i64,
    biz_type: String,
    biz_ref: Option<String>,
    note: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_month: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
}

#[derive(Serialize)]
struct Recharge {
    request_id: String,
    amount_cents: i64,
    status: String,
    #[serde(with = "time::serde::rfc3339::option")]
    expires_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    can_pay: bool,
}

#[derive(Serialize)]
struct List<T> {
    #[serde(skip_serializing_if = "Option::is_none")]
    user_id: Option<String>,
    items: Vec<T>,
    total: i64,
    page: u32,
    page_size: u32,
}

pub(super) async fn balance(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let result = sqlx::query_as::<_, (i64, i64, String)>(
        "SELECT balance_cents, frozen_cents, CAST(status AS CHAR) FROM wallet_account
         WHERE user_id = ? AND deleted_at IS NULL LIMIT 1",
    )
    .bind(user)
    .fetch_optional(&service.db)
    .await;
    let (balance, frozen, status) = match result {
        Ok(Some(row)) => row,
        Ok(None) => (0, 0, "active".into()),
        Err(cause) => return failed(&id, "钱包暂时无法读取", cause),
    };
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        json!({
            "balance_cents": balance, "frozen_cents": frozen, "available_cents": balance.saturating_sub(frozen).max(0),
            "status": status
        }),
    )
}

pub(super) async fn transactions(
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
    let direction = paging::query(raw, "direction");
    let direction = match direction.as_deref().unwrap_or_default().trim() {
        "" => None,
        value @ ("in" | "out") => Some(value),
        _ => return bad_request(&id, "收支方向无效", &[]),
    };
    let mut count = QueryBuilder::new("SELECT COUNT(*)");
    txn_filter(&mut count, user, direction);
    let total = match count.build_query_scalar().fetch_one(&service.db).await {
        Ok(total) => total,
        Err(cause) => return failed(&id, "资金流水暂时无法读取", cause),
    };
    let mut records = QueryBuilder::new(
        "SELECT id, txn_no, user_id, wallet_account_id, CAST(direction AS CHAR) AS direction,
                amount_cents, balance_after_cents, CAST(biz_type AS CHAR) AS biz_type,
                biz_ref, note, created_month, created_at",
    );
    txn_filter(&mut records, user, direction);
    let items = records
        .push(" ORDER BY id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(|row: MySqlRow| {
            Ok(Transaction {
                id: row.try_get("id")?,
                txn_no: row.try_get("txn_no")?,
                user_id: row.try_get("user_id")?,
                wallet_account_id: row.try_get("wallet_account_id")?,
                direction: row.try_get("direction")?,
                amount_cents: row.try_get("amount_cents")?,
                balance_after_cents: row.try_get("balance_after_cents")?,
                biz_type: row.try_get("biz_type")?,
                biz_ref: row.try_get("biz_ref")?,
                note: row.try_get("note")?,
                created_month: row
                    .try_get::<Date, _>("created_month")?
                    .midnight()
                    .assume_utc(),
                created_at: row
                    .try_get::<PrimitiveDateTime, _>("created_at")?
                    .assume_utc(),
            })
        })
        .fetch_all(&service.db)
        .await;
    match items {
        Ok(items) => list(&id, None, page, total, items),
        Err(cause) => failed(&id, "资金流水暂时无法读取", cause),
    }
}

fn txn_filter(query: &mut QueryBuilder<MySql>, user: u64, direction: Option<&str>) {
    query
        .push(" FROM wallet_txn WHERE user_id = ")
        .push_bind(user);
    if let Some(direction) = direction {
        query.push(" AND direction = ").push_bind(direction);
    }
}

pub(super) async fn recharges(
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
    let now = OffsetDateTime::now_utc();
    let total = match sqlx::query_scalar(
        "SELECT COUNT(*) FROM wallet_recharge_request r
         JOIN payment_order p ON p.id = r.payment_order_id AND p.user_id = r.user_id
         WHERE r.user_id = ?",
    )
    .bind(user)
    .fetch_one(&service.db)
    .await
    {
        Ok(count) => count,
        Err(cause) => return failed(&id, READ_FAILED, cause),
    };
    let items = sqlx::query(
        "SELECT r.request_id, r.amount_cents, r.created_at, CAST(p.status AS CHAR) AS status, p.expired_at
         FROM wallet_recharge_request r JOIN payment_order p ON p.id = r.payment_order_id AND p.user_id = r.user_id
         WHERE r.user_id = ? ORDER BY r.created_at DESC, r.request_id LIMIT ? OFFSET ?",
    ).bind(user).bind(page.size).bind(page.offset()).try_map(|row: MySqlRow| {
        let expires_at = row.try_get::<Option<PrimitiveDateTime>, _>("expired_at")?.map(PrimitiveDateTime::assume_utc);
        let status: String = row.try_get("status")?;
        let can_pay = status == "initiated" && expires_at.is_some_and(|at| at > now);
        Ok(Recharge {
            request_id: row.try_get("request_id")?,
            amount_cents: row.try_get("amount_cents")?,
            status, expires_at,
            created_at: row.try_get::<PrimitiveDateTime, _>("created_at")?.assume_utc(),
            can_pay,
        })
    }).fetch_all(&service.db).await;
    match items {
        Ok(items) => list(&id, Some(user), page, total, items),
        Err(cause) => failed(&id, READ_FAILED, cause),
    }
}

fn list<T: Serialize>(
    id: &RequestId,
    user: Option<u64>,
    page: paging::Page,
    total: i64,
    items: Vec<T>,
) -> Response {
    respond(
        id,
        StatusCode::OK,
        0,
        "ok",
        List {
            user_id: user.map(|value| value.to_string()),
            items,
            total,
            page: page.number,
            page_size: page.size,
        },
    )
}

fn failed(id: &RequestId, message: &str, cause: sqlx::Error) -> Response {
    tracing::warn!(%cause, "读取用户钱包失败");
    error(id, StatusCode::SERVICE_UNAVAILABLE, 5003, message)
}
