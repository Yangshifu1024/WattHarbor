//! 设备启动使用已付清订单和不可变的在线卡首购信息。

pub(crate) mod automation;
mod repo;
pub(crate) mod result;

use axum::{
    Extension,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::StatusCode,
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use protocol_dc589::platform::card_balance_units;
use serde::Serialize;
use serde_json::Value;
use sqlx::MySqlPool;

#[derive(Serialize)]
struct PendingReply {
    items: Vec<repo::PendingOrder>,
}

/// 支付扫描按主键游标返回待启动集合，空页仍为数组。
pub(super) async fn pending(
    State(db): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    RawQuery(query): RawQuery,
) -> Response {
    let after = super::first_query(query.as_deref(), "after_id");
    let Some(after) = super::unsigned(after.as_deref().unwrap_or("0")) else {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid paid start cursor",
            Value::Null,
        );
    };
    match repo::pending(&db, after).await {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", PendingReply { items }),
        Err(_) => respond(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "paid orders unavailable",
            Value::Null,
        ),
    }
}

#[derive(Serialize)]
struct AuthorizationReply {
    #[serde(flatten)]
    paid: repo::Paid,
    consumer_type: u8,
    card_number: u32,
    card_balance_units: u16,
}

pub(super) async fn authorize(
    State(db): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    order_no: Result<Path<String>, PathRejection>,
) -> Response {
    let order_no = order_no.ok().map(|Path(value)| value).unwrap_or_default();
    let order_no = order_no.trim();
    if order_no.is_empty() || order_no.len() > 64 {
        return respond(
            &id,
            StatusCode::BAD_REQUEST,
            1005,
            "invalid order number",
            Value::Null,
        );
    }
    let paid = match repo::paid(&db, order_no).await {
        Ok(Some(paid)) => paid,
        Ok(None) => {
            return respond(
                &id,
                StatusCode::CONFLICT,
                2000,
                "order is not fully paid",
                Value::Null,
            );
        }
        Err(_) => {
            return respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "order storage unavailable",
                Value::Null,
            );
        }
    };
    let (consumer_type, card_number, balance_units) =
        match repo::card_snapshot(&db, paid.charge_order_id).await {
            Ok(None) => (2, 0, 0),
            Ok(Some((number, balance))) => {
                let parsed = number
                    .bytes()
                    .all(|byte| byte.is_ascii_digit())
                    .then(|| number.parse::<u32>().ok())
                    .flatten()
                    .filter(|number| *number > 0);
                let Some(card_number) = parsed else {
                    return respond(&id, StatusCode::CONFLICT, 2000, "冻结卡号无效", Value::Null);
                };
                (3, card_number, card_balance_units(balance))
            }
            Err(_) => {
                return respond(
                    &id,
                    StatusCode::SERVICE_UNAVAILABLE,
                    5001,
                    "刷卡执行快照暂不可读取",
                    Value::Null,
                );
            }
        };
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        AuthorizationReply {
            paid,
            consumer_type,
            card_number,
            card_balance_units: balance_units,
        },
    )
}
