//! 后台钱包风控查询、审核及解冻入口。

use std::net::SocketAddr;

use axum::{
    Extension,
    body::Bytes,
    extract::{
        ConnectInfo, Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use serde::{Deserialize, de::DeserializeOwned};
use serde_json::{Value, json};

use super::{Service, bad_request, client_ip, failure, require_permission};
use crate::{
    audit::Actor,
    paging,
    wallet::{refund, risk},
};

const REVIEW: &str = "finance.wallet_risk.review";
const RELEASE: &str = "finance.wallet_risk.release";

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Review {
    approved: Option<bool>,
    comment: String,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Release {
    comment: String,
}

pub(super) async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let actor = match require_permission(&service, &headers, REVIEW).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let filter = paging::query(raw, "status");
    let status = filter.as_deref().unwrap_or_default();
    let keyword = paging::query(raw, "keyword");
    if !matches!(status, "" | "pending" | "reviewed")
        || keyword.is_some_and(|value| value.trim().chars().count() > 128)
    {
        return bad_request(&id, "关键词过长或状态无效");
    }
    let access = risk::Access {
        review: matches!(actor.role.as_str(), "customer_finance" | "customer_cs"),
        release: actor.role == "customer_finance" && actor.permits(RELEASE),
    };
    match risk::list(&service.db, &page, status == "reviewed", access).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items":items,"total":total,"page":page.number,"page_size":page.size}),
        ),
        Err(cause) => resource_failure(&id, risk::Error::Storage(cause)),
    }
}

pub(super) async fn review(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let admin = match require_permission(&service, &headers, REVIEW).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    if !matches!(admin.role.as_str(), "customer_finance" | "customer_cs") {
        return respond(
            &id,
            StatusCode::FORBIDDEN,
            1003,
            "须由财务或客服风控审核人员操作",
            Value::Null,
        );
    }
    let input: Review = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let Some(approved) = input.approved.filter(|_| valid_comment(&input.comment)) else {
        return bad_request(&id, "请填写审核结论及有效依据");
    };
    let Some(request) = request_id(path) else {
        return resource_failure(&id, risk::Error::Storage(sqlx::Error::RowNotFound));
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let actor = Actor {
        id: admin.id,
        username: &admin.username,
        client_ip: &ip,
    };
    match risk::review(&service.db, &actor, &request, approved, &input.comment).await {
        Ok(reply) => respond(&id, StatusCode::OK, 0, "ok", reply),
        Err(cause) => resource_failure(&id, cause),
    }
}

pub(super) async fn release(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let admin = match require_permission(&service, &headers, RELEASE).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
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
    let input: Release = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    if !valid_comment(&input.comment) {
        return bad_request(&id, "请填写有效解冻依据");
    }
    let Some(request) = request_id(path) else {
        return resource_failure(&id, risk::Error::Storage(sqlx::Error::RowNotFound));
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let actor = Actor {
        id: admin.id,
        username: &admin.username,
        client_ip: &ip,
    };
    match risk::release(&service.db, &actor, &request, &input.comment).await {
        Ok(reply) => respond(&id, StatusCode::OK, 0, "ok", reply),
        Err(cause) => resource_failure(&id, cause),
    }
}

fn request_id(path: Result<Path<String>, PathRejection>) -> Option<String> {
    let Path(value) = path.ok()?;
    ((1..=36).contains(&value.len()) && value.is_ascii()).then_some(value)
}

fn valid_comment(comment: &str) -> bool {
    !comment.trim().is_empty()
        && comment.chars().count() <= 255
        && !comment.chars().any(char::is_control)
}

fn resource_input<T: DeserializeOwned + Default>(
    body: Result<Bytes, BytesRejection>,
) -> Result<T, &'static str> {
    const INVALID: &str = "请求内容无效或包含未知字段";
    let bytes = body.map_err(|_| INVALID)?;
    let mut decoder = serde_json::Deserializer::from_slice(&bytes);
    let value = Option::<T>::deserialize(&mut decoder).map_err(|_| INVALID)?;
    decoder.end().map_err(|_| "请求只能包含一个 JSON 对象")?;
    Ok(value.unwrap_or_default())
}

fn resource_failure(id: &RequestId, cause: risk::Error) -> Response {
    let (status, code, message) = match &cause {
        risk::Error::Conflict | risk::Error::Reservation(refund::Error::Conflict) => (
            StatusCode::CONFLICT,
            2009,
            "当前记录状态不允许此操作，请刷新后重试",
        ),
        risk::Error::Storage(sqlx::Error::RowNotFound)
        | risk::Error::Reservation(refund::Error::Storage(sqlx::Error::RowNotFound)) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        _ => {
            tracing::warn!(%cause, "钱包风控操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
