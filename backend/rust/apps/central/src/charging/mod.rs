//! 充电订单授权及生命周期接口。

mod start;
mod stop;

use axum::{Router, middleware, routing::get};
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
        .route_layer(middleware::from_fn_with_state(
            token_digest(token),
            authenticate,
        ))
        .with_state(db)
}
