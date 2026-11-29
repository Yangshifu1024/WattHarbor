//! 后台人工退款、双审与队列读写。

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, post},
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
};
use serde::Deserialize;
use serde_json::{Value, json};
use sqlx::{MySql, Transaction};

use super::{
    Service, bad_request, client_ip, failure,
    repo::{Profile, lock_management_profile},
    require_permission,
    resource::{path_id, resource_input},
};
use crate::{
    audit::{self, Actor, Change},
    paging,
    refunds::{
        Error,
        management::{self, ManualRequest, ReviewRequest, valid_reason},
        view,
    },
};

const READ: &str = "finance.refund.read";
const CREATE: &str = "order.refund.create";
const REVIEW: &str = "order.refund.review";
const RETRY: &str = "finance.refund.retry";

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route(
            "/api/v1/admin/orders/{id}/refunds",
            get(for_order).post(create),
        )
        .route("/api/v1/admin/billing/refunds", get(list))
        .route(
            "/api/v1/admin/billing/refunds/{number}/approve",
            action(Action::Approve),
        )
        .route(
            "/api/v1/admin/billing/refunds/{number}/reject",
            action(Action::Reject),
        )
        .route(
            "/api/v1/admin/billing/refunds/{number}/retry",
            action(Action::Retry),
        )
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, READ).await {
        return failure(&id, cause);
    }
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let status = paging::query(raw, "status").unwrap_or_default();
    if !matches!(
        status.as_ref(),
        "" | "pending" | "processing" | "success" | "failed" | "rejected"
    ) || paging::query(raw, "keyword").is_some_and(|value| value.trim().chars().count() > 128)
    {
        return bad_request(&id, "关键词过长或状态无效");
    }
    let number = paging::query(raw, "refund_no").unwrap_or_default();
    if number.len() > 64 {
        return bad_request(&id, "退款单号过长");
    }
    match view::list(&service.db, &page, &status, &number).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items":items,"total":total,"page":page.number,"page_size":page.size,
            }),
        ),
        Err(cause) => failed(&id, cause.into(), false),
    }
}

async fn for_order(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let actor = match require_permission(&service, &headers, READ).await {
        Ok(actor) => actor,
        Err(cause) => return failure(&id, cause),
    };
    let Some(order) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    if !actor.permits("order.read") {
        return respond(
            &id,
            StatusCode::FORBIDDEN,
            1003,
            "当前权限不足",
            Value::Null,
        );
    }
    match view::for_order(&service.db, order).await {
        Ok(items) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"order_id":order,"total":items.len(),"items":items}),
        ),
        Err(cause) => failed(&id, cause.into(), false),
    }
}

async fn create(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let actor = match require_permission(&service, &headers, CREATE).await {
        Ok(actor) => actor,
        Err(cause) => return failure(&id, cause),
    };
    let Some(order) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let input: ManualRequest = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    if !input.valid() {
        return bad_request(&id, "请填写有效请求编号、正整数退款分值和退款原因");
    }
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let (mut tx, current) = match begin(&service, &actor, CREATE).await {
        Ok(values) => values,
        Err(cause) => return failure(&id, cause),
    };
    let result = async {
        let result = management::create(&mut tx, current.id, order, &input).await?;
        if let Some(record) = result.new_record {
            append(
                &mut tx,
                &current,
                &ip,
                &input.request_id,
                "request",
                record,
                json!(input),
            )
            .await?;
        }
        tx.commit().await?;
        Ok::<_, Error>(result)
    }
    .await;
    match result {
        Ok(result) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "created":result.new_record.is_some(),"refund_no":result.number,"request_id":input.request_id,
            }),
        ),
        Err(cause) => failed(&id, cause, true),
    }
}

#[derive(Clone, Copy)]
enum Action {
    Approve,
    Reject,
    Retry,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct RetryRequest {
    reason: String,
}

enum Input {
    Review(ReviewRequest),
    Retry(RetryRequest),
}

impl Action {
    fn input(self, body: Result<Bytes, BytesRejection>) -> Result<Input, &'static str> {
        match self {
            Self::Retry => {
                let input: RetryRequest = resource_input(body)?;
                if !valid_reason(&input.reason) {
                    return Err("请填写重试原因");
                }
                Ok(Input::Retry(input))
            }
            _ => {
                let input: ReviewRequest = resource_input(body)?;
                let text = if matches!(self, Self::Approve) {
                    &input.approve_comment
                } else {
                    &input.reason
                };
                if !valid_reason(text) {
                    return Err("请填写 1–255 字审核意见");
                }
                Ok(Input::Review(input))
            }
        }
    }
}

fn action(action: Action) -> axum::routing::MethodRouter<Service> {
    post(
        move |State(service): State<Service>,
              Extension(id): Extension<RequestId>,
              ConnectInfo(peer): ConnectInfo<SocketAddr>,
              headers: HeaderMap,
              path: Result<Path<String>, PathRejection>,
              body: Result<Bytes, BytesRejection>| async move {
            let review = !matches!(action, Action::Retry);
            let permission = if review { REVIEW } else { RETRY };
            let actor = match require_permission(&service, &headers, permission).await {
                Ok(actor) => actor,
                Err(cause) => return failure(&id, cause),
            };
            if review && actor.role != "customer_finance" {
                return finance_only(&id);
            }
            let Ok(Path(number)) = path else {
                return failed(&id, sqlx::Error::RowNotFound.into(), false);
            };
            let input = match action.input(body) {
                Ok(input) => input,
                Err(message) => return bad_request(&id, message),
            };
            let ip = client_ip(peer, &headers, &service.trusted).to_string();
            let (mut tx, current) = match begin(&service, &actor, permission).await {
                Ok(values) => values,
                Err(cause) => return failure(&id, cause),
            };
            if review && current.role != "customer_finance" {
                return finance_only(&id);
            }
            let result = async {
                let (record, event, after, reply) = match input {
                    Input::Review(input) => {
                        let (record, event) = management::review(
                            &mut tx,
                            &number,
                            current.id,
                            matches!(action, Action::Approve),
                            &input,
                        )
                        .await?;
                        (record, event, json!(input), json!({"review_status":event}))
                    }
                    Input::Retry(input) => {
                        let record = management::retry(&mut tx, &number).await?;
                        (
                            record,
                            "retry",
                            json!({"reason":input.reason}),
                            json!({"scheduled":true}),
                        )
                    }
                };
                append(&mut tx, &current, &ip, id.as_str(), event, record, after).await?;
                tx.commit().await?;
                Ok::<_, Error>(reply)
            }
            .await;
            match result {
                Ok(reply) => respond(&id, StatusCode::OK, 0, "ok", reply),
                Err(cause) => failed(&id, cause, false),
            }
        },
    )
}

async fn begin(
    service: &Service,
    actor: &Profile,
    permission: &str,
) -> Result<(Transaction<'static, MySql>, Profile), super::Error> {
    let mut tx = begin_read_committed(&service.db).await?;
    let current = lock_management_profile(&mut tx, actor, permission).await?;
    Ok((tx, current))
}

async fn append(
    tx: &mut Transaction<'_, MySql>,
    actor: &Profile,
    ip: &str,
    request: &str,
    action: &str,
    record: u64,
    after: Value,
) -> Result<(), sqlx::Error> {
    audit::append(
        tx,
        &Actor {
            id: actor.id,
            username: &actor.username,
            client_ip: ip,
        },
        Change {
            module: "refund",
            action,
            target_id: record,
            request_id: request,
            before: Value::Null,
            after,
        },
    )
    .await
}

fn finance_only(id: &RequestId) -> Response {
    respond(
        id,
        StatusCode::FORBIDDEN,
        1003,
        "须由拥有审核权限的客户财务人员执行",
        Value::Null,
    )
}

fn failed(id: &RequestId, cause: Error, creating: bool) -> Response {
    let (status, code, message) = match &cause {
        Error::Unsettled if creating => (
            StatusCode::CONFLICT,
            2000,
            "订单尚未完成费用结算，请结算后再申请退款",
        ),
        Error::Unsettled | Error::Conflict => (
            StatusCode::CONFLICT,
            2009,
            "当前记录状态不允许此操作，请刷新后重试",
        ),
        Error::Storage(sqlx::Error::RowNotFound) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        Error::Storage(sqlx::Error::Database(error)) if error.is_unique_violation() => {
            (StatusCode::CONFLICT, 2009, "编码已存在，请使用其他编码")
        }
        _ => {
            tracing::warn!(%cause,"后台退款操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
