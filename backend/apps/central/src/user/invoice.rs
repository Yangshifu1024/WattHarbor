//! 用户发票申请读取已确认费用，按订单锁与现有唯一键防止重复申请。

use axum::{
    Extension,
    body::Bytes,
    extract::{RawQuery, State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::{
    http::{RequestId, bad_request, respond},
    mysql::begin_read_committed,
};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySqlPool, Row, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime};
use uuid::Uuid;

use super::{Service, error, require};
use crate::paging;

#[derive(Default, Deserialize)]
#[serde(default)]
struct Application {
    request_id: String,
    order_no: String,
    invoice_type: String,
    title: String,
    tax_no: Option<String>,
    email: Option<String>,
}

#[derive(Serialize)]
struct Applied {
    invoice_no: String,
    id: u64,
    review_status: &'static str,
    total_cents: i64,
}

#[derive(Serialize)]
struct Invoice {
    id: u64,
    invoice_no: String,
    biz_type: String,
    biz_id: u64,
    total_cents: i64,
    invoice_type: String,
    title: String,
    tax_no: Option<String>,
    email: Option<String>,
    review_status: String,
    reject_reason: Option<String>,
    invoice_url: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
}

#[derive(Deserialize)]
struct Receipt {
    #[serde(rename = "electric_cents")]
    _electric_cents: Option<i64>,
    #[serde(rename = "service_cents")]
    _service_cents: Option<i64>,
    total_cents: Option<i64>,
}

#[derive(Debug, thiserror::Error)]
enum Error {
    #[error("订单不存在")]
    Missing,
    #[error("订单暂时无法读取")]
    Lookup(#[source] sqlx::Error),
    #[error("订单尚未完成，暂不能申请发票")]
    Unfinished,
    #[error("订单尚未计费，暂不能申请发票")]
    Unbilled(#[source] sqlx::Error),
    #[error("订单金额为零，暂不能申请发票")]
    Zero,
    #[error("该订单已申请过发票")]
    Duplicate,
    #[error("数据暂时无法保存，请稍后重试")]
    Storage(#[from] sqlx::Error),
}

pub(super) async fn list(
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
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items": items, "total": total, "page": page.number, "page_size": page.size}),
        ),
        Err(cause) => {
            tracing::warn!(%cause, "用户发票列表查询失败");
            error(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "发票记录暂时无法读取",
            )
        }
    }
}

pub(super) async fn apply(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let user = match require(&service.db, &service.cache, &service.jwt, &headers).await {
        Ok(user) => user,
        Err(cause) => return cause.authenticated_response(&id),
    };
    let Some(input) = body
        .ok()
        .and_then(|body| serde_json::from_slice::<Application>(&body).ok())
    else {
        return bad_request(&id, "发票申请无效", &[]);
    };
    if let Err(message) = input.validate() {
        return bad_request(&id, message, &[]);
    }
    if input.invoice_type.is_empty() {
        return error(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "数据暂时无法保存，请稍后重试",
        );
    }
    match create(&service.db, user, &input).await {
        Ok(result) => respond(&id, StatusCode::OK, 0, "ok", result),
        Err(cause) => {
            let (status, code) = match &cause {
                Error::Missing => (StatusCode::NOT_FOUND, 1004),
                Error::Unfinished | Error::Unbilled(_) | Error::Zero | Error::Duplicate => {
                    (StatusCode::CONFLICT, 2009)
                }
                Error::Lookup(_) | Error::Storage(_) => {
                    tracing::warn!(?cause, "用户发票申请未保存");
                    (StatusCode::SERVICE_UNAVAILABLE, 5003)
                }
            };
            error(&id, status, code, &cause.to_string())
        }
    }
}

impl Application {
    fn validate(&self) -> Result<(), &'static str> {
        if Uuid::parse_str(&self.request_id).is_err() || self.order_no.trim().is_empty() {
            return Err("请提供 UUID 请求号与订单号");
        }
        if !matches!(self.invoice_type.as_str(), "" | "normal" | "vat_special") {
            return Err("发票类型无效");
        }
        let title = self.title.trim();
        if title.is_empty() || title.chars().count() > 128 {
            return Err("发票抬头无效");
        }
        if self
            .tax_no
            .as_deref()
            .is_some_and(|value| value.chars().count() > 32)
        {
            return Err("税号过长");
        }
        if self
            .email
            .as_deref()
            .is_some_and(|value| value.len() > 128 || (!value.is_empty() && !value.contains('@')))
        {
            return Err("邮箱格式无效");
        }
        Ok(())
    }
}

async fn create(db: &MySqlPool, user: u64, input: &Application) -> Result<Applied, Error> {
    let mut tx = begin_read_committed(db).await?;
    let (order, status): (u64, String) = sqlx::query_as(
        "SELECT id, CAST(status AS CHAR) FROM charge_order
         WHERE order_no = ? AND user_id = ? AND deleted_at IS NULL LIMIT 1 FOR UPDATE",
    )
    .bind(&input.order_no)
    .bind(user)
    .fetch_optional(&mut *tx)
    .await
    .map_err(Error::Lookup)?
    .ok_or(Error::Missing)?;
    if !matches!(status.as_str(), "completed" | "refunding" | "refunded") {
        return Err(Error::Unfinished);
    }
    let Json(raw): Json<Value> =
        sqlx::query_scalar("SELECT result_json FROM charge_fee_receipt WHERE charge_order_id = ?")
            .bind(order)
            .fetch_one(&mut *tx)
            .await
            .map_err(Error::Unbilled)?;
    let total_cents = serde_json::from_value::<Receipt>(raw)
        .ok()
        .and_then(|fee| fee.total_cents)
        .filter(|value| *value > 0)
        .ok_or(Error::Zero)?;
    let invoice_no = format!(
        "INV{}",
        input.request_id.replace('-', "").to_ascii_uppercase()
    );
    let title = input.title.trim();
    let tax_no = input.tax_no.as_deref().unwrap_or_default().trim();
    let email = input.email.as_deref().unwrap_or_default().trim();
    let previous = sqlx::query(
        "SELECT id, user_id, CAST(biz_type AS CHAR) AS biz_type, biz_id, total_cents,
         CAST(invoice_type AS CHAR) AS invoice_type, title, tax_no, email
         FROM invoice_request WHERE invoice_no = ? LIMIT 1",
    )
    .bind(&invoice_no)
    .fetch_optional(&mut *tx)
    .await?;
    let id = if let Some(row) = previous {
        if row.try_get::<u64, _>("user_id")? != user
            || row.try_get::<&str, _>("biz_type")? != "charge"
            || row.try_get::<u64, _>("biz_id")? != order
            || row.try_get::<i64, _>("total_cents")? != total_cents
            || row.try_get::<&str, _>("invoice_type")? != input.invoice_type
            || row.try_get::<&str, _>("title")? != title
            || row
                .try_get::<Option<&str>, _>("tax_no")?
                .unwrap_or_default()
                != tax_no
            || row.try_get::<Option<&str>, _>("email")?.unwrap_or_default() != email
        {
            return Err(Error::Duplicate);
        }
        row.try_get("id")?
    } else {
        let result = sqlx::query(
            "INSERT INTO invoice_request (invoice_no, user_id, biz_type, biz_id, total_cents,
             invoice_type, title, tax_no, email, review_status)
             VALUES (?, ?, 'charge', ?, ?, ?, ?, ?, ?, 'pending')",
        )
        .bind(&invoice_no)
        .bind(user)
        .bind(order)
        .bind(total_cents)
        .bind(&input.invoice_type)
        .bind(title)
        .bind(tax_no)
        .bind(email)
        .execute(&mut *tx)
        .await;
        match result {
            Ok(inserted) => inserted.last_insert_id(),
            Err(sqlx::Error::Database(error)) if error.is_unique_violation() => {
                return Err(Error::Duplicate);
            }
            Err(error) => return Err(error.into()),
        }
    };
    tx.commit().await?;
    Ok(Applied {
        invoice_no,
        id,
        review_status: "pending",
        total_cents,
    })
}

async fn load(
    db: &MySqlPool,
    user: u64,
    page: &paging::Page,
) -> Result<(Vec<Invoice>, i64), sqlx::Error> {
    let total: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM invoice_request WHERE user_id = ? AND deleted_at IS NULL",
    )
    .bind(user)
    .fetch_one(db)
    .await?;
    let items = sqlx::query(
        "SELECT id, invoice_no, CAST(biz_type AS CHAR) AS biz_type, biz_id, total_cents,
         CAST(invoice_type AS CHAR) AS invoice_type, title, tax_no, email, CAST(review_status AS CHAR) AS review_status,
         reject_reason, invoice_url, created_at FROM invoice_request
         WHERE user_id = ? AND deleted_at IS NULL ORDER BY id DESC LIMIT ? OFFSET ?",
    ).bind(user).bind(page.size).bind(page.offset()).try_map(|row: MySqlRow| {
        Ok(Invoice {
            id: row.try_get("id")?,
            invoice_no: row.try_get("invoice_no")?,
            biz_type: row.try_get("biz_type")?,
            biz_id: row.try_get("biz_id")?,
            total_cents: row.try_get("total_cents")?,
            invoice_type: row.try_get("invoice_type")?,
            title: row.try_get("title")?,
            tax_no: row.try_get("tax_no")?,
            email: row.try_get("email")?,
            review_status: row.try_get("review_status")?,
            reject_reason: row.try_get("reject_reason")?,
            invoice_url: row.try_get("invoice_url")?,
            created_at: row.try_get::<PrimitiveDateTime, _>("created_at")?.assume_utc(),
        })
    }).fetch_all(db).await?;
    Ok((items, total))
}
