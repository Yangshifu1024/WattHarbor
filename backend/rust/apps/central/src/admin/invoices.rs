//! 发票后台列表与人工双审入口。

mod review;

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, post},
};
use backend_infra::http::{RequestId, respond};
use reqwest::Url;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{Row, mysql::MySqlRow};
use time::{OffsetDateTime, PrimitiveDateTime};

use super::{
    Service, bad_request, client_ip, failure, require_permission, resource, resource_input,
};
use crate::audit::Actor;

const PERMISSION: &str = "invoice.review";

#[derive(Clone, Copy)]
enum Action {
    Approve,
    Reject,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    invoice_url: Option<String>,
    reason: Option<String>,
}

#[derive(Serialize)]
struct Invoice {
    invoice_request_id: u64,
    invoice_no: String,
    user_id: String,
    biz_type: String,
    biz_id: u64,
    total_cents: i64,
    invoice_type: String,
    title: String,
    tax_no: Option<String>,
    email: Option<String>,
    review_status: String,
    queue_review_status: String,
    queue_reject_reason: Option<String>,
    first_reviewer_id: Option<String>,
    second_reviewer_id: Option<String>,
    reject_reason: Option<String>,
    invoice_url: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
}

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/billing/invoices", get(list))
        .route(
            "/api/v1/admin/billing/invoices/{id}/approve",
            post(decide).layer(Extension(Action::Approve)),
        )
        .route(
            "/api/v1/admin/billing/invoices/{id}/reject",
            post(decide).layer(Extension(Action::Reject)),
        )
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "finance.read").await {
        return failure(&id, cause);
    }
    let rows = sqlx::query(
        "SELECT i.id AS invoice_request_id, i.invoice_no, i.user_id, CAST(i.biz_type AS CHAR) AS biz_type,
         i.biz_id, i.total_cents, CAST(i.invoice_type AS CHAR) AS invoice_type, i.title, i.tax_no, i.email,
         CAST(i.review_status AS CHAR) AS review_status,
         COALESCE(CAST(r.review_status AS CHAR), CAST(i.review_status AS CHAR)) AS queue_review_status,
         r.reject_reason AS queue_reject_reason, r.first_reviewer_id, r.second_reviewer_id,
         i.reject_reason, COALESCE(r.invoice_url, i.invoice_url) AS invoice_url, i.created_at
         FROM invoice_request i LEFT JOIN invoice_admin_review r ON r.invoice_request_id = i.id
         WHERE i.deleted_at IS NULL ORDER BY i.id DESC",
    ).try_map(row).fetch_all(&service.db).await;
    match rows {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", json!({"items": items})),
        Err(cause) => resource_failure(&id, cause.into()),
    }
}

async fn decide(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    Extension(action): Extension<Action>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let admin = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(invoice) = resource::path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    if admin.role != "customer_finance" {
        return respond(
            &id,
            StatusCode::FORBIDDEN,
            1003,
            "须由拥有审核权限的客户财务人员执行",
            Value::Null,
        );
    }
    let input: Input = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let url = input.invoice_url.as_deref().unwrap_or_default();
    let reason = input.reason.as_deref().unwrap_or_default();
    let valid = match action {
        Action::Approve => invoice_url(url),
        Action::Reject => !reason.trim().is_empty() && reason.chars().count() <= 255,
    };
    if !valid {
        return bad_request(&id, "请填写 HTTPS 发票链接或拒绝原因");
    }
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let actor = Actor {
        id: admin.id,
        username: &admin.username,
        client_ip: &ip,
    };
    let decision = review::Decision {
        action,
        url,
        reason,
    };
    match review::apply(&service.db, &actor, invoice, decision, id.as_str()).await {
        Ok(status) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"review_status": status}),
        ),
        Err(cause) => resource_failure(&id, cause),
    }
}

fn invoice_url(value: &str) -> bool {
    if value.len() > 512 || value.trim() != value || value.chars().any(char::is_control) {
        return false;
    }
    let Some(authority) = value
        .split_once("://")
        .filter(|(scheme, _)| scheme.eq_ignore_ascii_case("https"))
        .and_then(|(_, tail)| tail.split(['/', '?', '#']).next())
    else {
        return false;
    };
    !authority.is_empty()
        && !authority.contains(['@', '\\'])
        && Url::parse(value).is_ok_and(|url| url.host().is_some())
}

fn resource_failure(id: &RequestId, cause: review::Error) -> Response {
    let (status, code, message) = match &cause {
        review::Error::Conflict => (
            StatusCode::CONFLICT,
            2009,
            "当前记录状态不允许此操作，请刷新后重试",
        ),
        review::Error::Storage(sqlx::Error::RowNotFound) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        review::Error::Storage(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            (StatusCode::CONFLICT, 2009, "编码已存在，请使用其他编码")
        }
        _ => {
            tracing::warn!(%cause, "后台发票操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}

fn row(row: MySqlRow) -> Result<Invoice, sqlx::Error> {
    Ok(Invoice {
        invoice_request_id: row.try_get("invoice_request_id")?,
        invoice_no: row.try_get("invoice_no")?,
        user_id: row.try_get::<u64, _>("user_id")?.to_string(),
        biz_type: row.try_get("biz_type")?,
        biz_id: row.try_get("biz_id")?,
        total_cents: row.try_get("total_cents")?,
        invoice_type: row.try_get("invoice_type")?,
        title: row.try_get("title")?,
        tax_no: row.try_get("tax_no")?,
        email: row.try_get("email")?,
        review_status: row.try_get("review_status")?,
        queue_review_status: row.try_get("queue_review_status")?,
        queue_reject_reason: row.try_get("queue_reject_reason")?,
        first_reviewer_id: row
            .try_get::<Option<u64>, _>("first_reviewer_id")?
            .map(|id| id.to_string()),
        second_reviewer_id: row
            .try_get::<Option<u64>, _>("second_reviewer_id")?
            .map(|id| id.to_string()),
        reject_reason: row.try_get("reject_reason")?,
        invoice_url: row.try_get("invoice_url")?,
        created_at: row
            .try_get::<PrimitiveDateTime, _>("created_at")?
            .assume_utc(),
    })
}
