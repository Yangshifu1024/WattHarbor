//! 充电订单授权及生命周期接口。

mod start;
mod stop;
pub(crate) use start::automation::run as run_start_sync;

use std::borrow::Cow;

use axum::{
    Router,
    extract::DefaultBodyLimit,
    middleware,
    routing::{get, post},
};
use backend_infra::http::{authenticate, token_digest};
use sqlx::MySqlPool;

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
