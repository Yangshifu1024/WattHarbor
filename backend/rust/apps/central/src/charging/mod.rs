//! 充电订单授权及生命周期接口。

mod billing;
mod end;
mod evidence;
pub(crate) mod funding;
mod lifecycle;
pub(crate) mod live;
pub(crate) mod pricing;
mod start;
mod stop;
mod sync;
pub(crate) use billing::{Error as BillingError, management as meter_review, run as run_billing};
pub(crate) use stop::AutoStop;
pub(crate) use stop::{RequestError as StopRequestError, request as request_stop};
pub(crate) use sync::run as run_sync;

use std::borrow::Cow;

use axum::{
    Router,
    extract::DefaultBodyLimit,
    middleware,
    routing::{get, post},
};
use backend_infra::http::{authenticate, token_digest};
use sqlx::MySqlPool;
use time::{OffsetDateTime, UtcOffset};
use uuid::Uuid;

/// 授权只在内部监听端提供，所有已匹配的业务端点统一检查服务令牌。
pub fn internal_router(db: MySqlPool, token: &str) -> Router {
    Router::new()
        .route(
            "/api/v1/internal/charge-orders/{order_no}/start-authorization",
            get(start::authorize),
        )
        .route(
            "/api/v1/internal/charge-orders/{order_no}/stop-authorization",
            get(stop::authorize),
        )
        .route(
            "/api/v1/internal/charge-orders/paid-starts",
            get(start::pending),
        )
        .route(
            "/api/v1/internal/charge-orders/{order_no}/start-result",
            post(start::result::receive).layer(DefaultBodyLimit::max(16 << 10)),
        )
        .route(
            "/api/v1/internal/charge-orders/{order_no}/end-result",
            post(end::receive),
        )
        .route("/api/v1/internal/billing/dispatch", post(billing::dispatch))
        .route_layer(middleware::from_fn_with_state(
            token_digest(token),
            authenticate,
        ))
        .with_state(db)
}

/// 查询重复字段时沿用 Go 的首值，ID 保持完整的无符号十进制。
fn first_query<'a>(query: Option<&'a str>, name: &str) -> Option<Cow<'a, str>> {
    form_urlencoded::parse(query.unwrap_or_default().as_bytes())
        .find(|(key, _)| key == name)
        .map(|(_, value)| value)
}

fn unsigned(value: &str) -> Option<u64> {
    value
        .bytes()
        .all(|byte| byte.is_ascii_digit())
        .then(|| value.parse().ok())
        .flatten()
}

fn canonical_uuid(value: &str) -> bool {
    Uuid::parse_str(value).is_ok_and(|uuid| uuid.to_string() == value)
}

fn go_zero_time() -> OffsetDateTime {
    OffsetDateTime::from_unix_timestamp(-62_135_596_800).expect("Go 零时刻在有效时间范围内")
}

fn utc_millis(instant: OffsetDateTime) -> OffsetDateTime {
    let utc = instant.to_offset(UtcOffset::UTC);
    utc.replace_nanosecond(u32::from(utc.millisecond()) * 1_000_000)
        .expect("毫秒可转换为纳秒")
}
