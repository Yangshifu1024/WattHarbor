//! 后台人工计量、二次核实和最终金额。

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
use serde_json::{Value, json};

use super::{
    Service, bad_request, client_ip, failure,
    repo::lock_management_profile,
    require_permission,
    resource::{path_id, resource_input},
};
use crate::{
    audit::{self, Actor, Change},
    charging::{
        BillingError,
        meter_review::{self, Amount, Decision, Proposal},
    },
    paging,
};

const PERMISSION: &str = "billing.meter.review";
const CONFLICT: &str = "计量核实状态已变化、原始数据不一致或审核人重复，请刷新后重试";

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/billing/meter-reviews", get(list))
        .route(
            "/api/v1/admin/billing/meter-reviews/{id}/propose",
            mutation(Action::Propose),
        )
        .route(
            "/api/v1/admin/billing/meter-reviews/{id}/decide",
            mutation(Action::Decide),
        )
        .route(
            "/api/v1/admin/billing/meter-reviews/{id}/resolve-amount",
            mutation(Action::Amount),
        )
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "finance.read").await {
        return failure(&id, cause);
    }
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let status = paging::query(raw, "status").unwrap_or_default();
    let keyword = paging::query(raw, "keyword").unwrap_or_default();
    if keyword.trim().chars().count() > 128
        || !matches!(status.as_ref(), "" | "pending" | "resolved")
    {
        return bad_request(&id, "关键词过长或状态无效");
    }
    match meter_review::list(&service.db, &page, &status, keyword.trim()).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items":items,"total":total,"page":page.number,"page_size":page.size,
            }),
        ),
        Err(cause) => failed(&id, cause.into()),
    }
}

#[derive(Clone, Copy)]
enum Action {
    Propose,
    Decide,
    Amount,
}

enum Input {
    Propose(Proposal),
    Decide(Decision),
    Amount(Amount),
}

impl Action {
    fn parse(self, body: Result<Bytes, BytesRejection>) -> Result<Input, &'static str> {
        match self {
            Self::Propose => {
                let mut input: Proposal = resource_input(body)?;
                input.reason = input.reason.trim().to_owned();
                if !input.valid() {
                    return Err("请填写 UUID、核实依据及有效计量分段");
                }
                Ok(Input::Propose(input))
            }
            Self::Decide => {
                let mut input: Decision = resource_input(body)?;
                input.reason = input.reason.trim().to_owned();
                if !input.valid() {
                    return Err("请提供审核记录、决定和拒绝依据");
                }
                Ok(Input::Decide(input))
            }
            Self::Amount => {
                let mut input: Amount = resource_input(body)?;
                input.reason = input.reason.trim().to_owned();
                Ok(Input::Amount(input))
            }
        }
    }
}

fn mutation(action: Action) -> axum::routing::MethodRouter<Service> {
    post(
        move |State(service): State<Service>,
              Extension(id): Extension<RequestId>,
              ConnectInfo(peer): ConnectInfo<SocketAddr>,
              headers: HeaderMap,
              path: Result<Path<String>, PathRejection>,
              body: Result<Bytes, BytesRejection>| async move {
            let actor = match require_permission(&service, &headers, PERMISSION).await {
                Ok(actor) => actor,
                Err(cause) => return failure(&id, cause),
            };
            let Some(order) = path_id(path) else {
                return bad_request(&id, "ID 必须为正整数");
            };
            if actor.role != "customer_finance" {
                return finance_only(&id);
            }
            let input = match action.parse(body) {
                Ok(input) => input,
                Err(message) => return bad_request(&id, message),
            };
            let ip = client_ip(peer, &headers, &service.trusted).to_string();
            let mut tx = match begin_read_committed(&service.db).await {
                Ok(tx) => tx,
                Err(cause) => return failed(&id, cause.into()),
            };
            let current = match lock_management_profile(&mut tx, &actor, PERMISSION).await {
                Ok(current) => current,
                Err(super::Error::Database(cause)) => return failed(&id, cause.into()),
                Err(cause) => return failure(&id, cause),
            };
            if current.role != "customer_finance" {
                return finance_only(&id);
            }
            let auditor = Actor {
                id: current.id,
                username: &current.username,
                client_ip: &ip,
            };
            let result = async {
                let reply = match input {
                    Input::Propose(input) => {
                        let (review, created) =
                            meter_review::propose(&mut tx, order, current.id, &input).await?;
                        if created {
                            audit::append(
                                &mut tx,
                                &auditor,
                                Change {
                                    module: "meter_review",
                                    action: "propose",
                                    target_id: review.id,
                                    request_id: &input.request_id,
                                    before: Value::Null,
                                    after: json!(input),
                                },
                            )
                            .await?;
                        }
                        json!(review)
                    }
                    Input::Decide(input) => {
                        if let Some(previous) =
                            meter_review::decide(&mut tx, order, current.id, &input).await?
                        {
                            audit::append(
                                &mut tx,
                                &auditor,
                                Change {
                                    module: "meter_review",
                                    action: "decide",
                                    target_id: input.review_id,
                                    request_id: id.as_str(),
                                    before: json!(previous),
                                    after: json!(input),
                                },
                            )
                            .await?;
                        }
                        json!({"approved":input.approve})
                    }
                    Input::Amount(mut input) => {
                        input.charge_order_id = order;
                        input.actor_id = current.id;
                        if meter_review::resolve(&mut tx, &input).await? {
                            audit::append(
                                &mut tx,
                                &auditor,
                                Change {
                                    module: "manual_settlement",
                                    action: "resolve_amount",
                                    target_id: order,
                                    request_id: &input.request_id,
                                    before: Value::Null,
                                    after: json!(input),
                                },
                            )
                            .await?;
                        }
                        json!({"queued":true})
                    }
                };
                tx.commit().await?;
                Ok::<_, BillingError>(reply)
            }
            .await;
            match result {
                Ok(reply) => respond(&id, StatusCode::OK, 0, "ok", reply),
                Err(cause) => failed(&id, cause),
            }
        },
    )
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

fn failed(id: &RequestId, cause: BillingError) -> Response {
    let (status, code, message) = match cause {
        BillingError::Pricing(_) => {
            return bad_request(
                id,
                "计量分段须连续覆盖原始时段、总电量一致，且各段不得跨不同费率；价格快照必须有效",
            );
        }
        BillingError::Signer => (
            StatusCode::CONFLICT,
            2009,
            "首次核实人的账号或权限已失效，请拒绝后重新提交",
        ),
        BillingError::Conflict | BillingError::Json(_) => (StatusCode::CONFLICT, 2009, CONFLICT),
        BillingError::Storage(sqlx::Error::RowNotFound) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        BillingError::Storage(sqlx::Error::Database(ref error)) if error.is_unique_violation() => {
            (StatusCode::CONFLICT, 2009, "编码已存在，请使用其他编码")
        }
        _ => {
            tracing::warn!(%cause,"计量复核操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
