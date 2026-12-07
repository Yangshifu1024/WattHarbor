//! 内网运维入口合并原 Central 与 Worker 的诊断与流观测。

use std::{collections::BTreeMap, sync::Arc, time::Duration};

use axum::{
    Extension, Router, extract::State, http::StatusCode, middleware, response::Response,
    routing::get,
};
use backend_infra::{
    diagnostics::Scanners,
    http::{RequestId, authenticate, respond, token_digest},
};
use redis::aio::ConnectionManager;
use serde::Serialize;
use serde_json::Value;
use sqlx::MySqlPool;
use time::OffsetDateTime;
use tokio::time::{Instant, timeout};

const STREAMS: [&str; 5] = [
    "charge_events_stream",
    "charge_ended_stream",
    "refund_required_stream",
    "refund_succeeded_stream",
    "device_event_stream",
];

#[derive(Clone)]
struct Ops {
    db: MySqlPool,
    stream: Option<ConnectionManager>,
    scanners: Arc<Scanners>,
}

pub(crate) fn router(
    db: MySqlPool,
    stream: Option<ConnectionManager>,
    scanners: Arc<Scanners>,
    token: &str,
) -> Router {
    Router::new()
        .route("/api/v1/internal/diagnostics", get(diagnostics))
        .route("/api/v1/internal/worker/ops/streams", get(streams))
        .route_layer(middleware::from_fn_with_state(
            token_digest(token),
            authenticate,
        ))
        .with_state(Ops {
            db,
            stream,
            scanners,
        })
}

async fn diagnostics(State(ops): State<Ops>, Extension(id): Extension<RequestId>) -> Response {
    let deadline = Instant::now() + Duration::from_secs(1);
    let local = crate::admin::local_diagnostics(&ops.db, &ops.scanners, deadline).await;
    respond(&id, StatusCode::OK, 0, "ok", local)
}

#[derive(Serialize)]
struct StreamReply {
    pending: BTreeMap<&'static str, i64>,
    #[serde(with = "time::serde::rfc3339")]
    checked_at: OffsetDateTime,
}

async fn streams(State(ops): State<Ops>, Extension(id): Extension<RequestId>) -> Response {
    let unavailable = || {
        respond(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5003,
            "stream 状态暂时不可读",
            Value::Null,
        )
    };
    let Some(mut connection) = ops.stream else {
        return unavailable();
    };
    let result = timeout(Duration::from_secs(2), async move {
        let mut pending = BTreeMap::new();
        for name in STREAMS {
            let length: Option<i64> = redis::cmd("XLEN")
                .arg(name)
                .query_async(&mut connection)
                .await?;
            if let Some(length) = length {
                pending.insert(name, length);
            }
        }
        Ok::<_, redis::RedisError>(pending)
    })
    .await;
    let Ok(Ok(pending)) = result else {
        return unavailable();
    };
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        StreamReply {
            pending,
            checked_at: OffsetDateTime::now_utc(),
        },
    )
}

/// 仅挂载到受控内网路由器（`CENTRAL_INTERNAL_ADDR`，默认 `127.0.0.1:8081`）。
/// 公开 HTTP 路由器不得暴露 Prometheus 指标；Gateway 指标由调用方直接访问其内网端口采集。
pub(crate) fn metrics(local: backend_infra::metrics::Metrics) -> Router {
    Router::new()
        .route("/metrics", get(metrics_local))
        .with_state(local)
}

async fn metrics_local(State(local): State<backend_infra::metrics::Metrics>) -> Response {
    local.response("")
}
