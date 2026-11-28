//! Gateway 内部 HTTP 契约、服务令牌与统一响应。

mod cards;
mod compensation;
mod curve;
mod end_events;
mod evidence;
mod faults;
mod process;
mod provision;
mod sessions;
mod settlement;
mod start;
mod status;
mod stop;
mod sync;
mod vendors;

use std::{borrow::Cow, sync::Arc};

use axum::{
    Extension, Json, Router,
    body::Bytes,
    extract::{DefaultBodyLimit, Request, State, rejection::BytesRejection},
    http::{HeaderValue, StatusCode, header},
    middleware::{self, Next},
    response::{IntoResponse, Response},
    routing::{get, post},
};
use serde::{Serialize, de::DeserializeOwned};
use serde_json::Value;
use sha2::{Digest, Sha256};
use sqlx::MySqlPool;
use subtle::ConstantTimeEq;
use time::{OffsetDateTime, PrimitiveDateTime, UtcOffset};

use crate::repo::LatestSamples;
use crate::{central, device::Registry, ops};

/// 可回传给调用方的请求编号，沿用 Go 的允许字符和长度。
#[derive(Clone)]
struct RequestId(String);

/// 现有内部 JSON 信封，保留业务码、数据和同源请求编号。
#[derive(Serialize)]
struct Envelope<'a, T> {
    code: u16,
    message: &'a str,
    data: T,
    request_id: &'a str,
    trace_id: &'a str,
}

/// 注册内部接口。服务令牌只作用于已匹配的业务路由，便于独立健康探测。
pub fn router(
    pool: MySqlPool,
    token: String,
    latest: Arc<LatestSamples>,
    registry: Arc<Registry>,
    central: central::Client,
) -> Router {
    let expected: [u8; 32] = Sha256::digest(token.as_bytes()).into();
    Router::new()
        .route("/api/v1/internal/diagnostics", get(diagnostics))
        .route(
            "/api/v1/internal/charge-orders/{order_no}/process",
            get(process::get),
        )
        .route(
            "/api/v1/internal/charge-orders/{order_no}/curve",
            get(curve::get),
        )
        .route(
            "/api/v1/internal/devices/{device_id}/charging-samples",
            get(evidence::single),
        )
        .route("/api/v1/internal/charging-evidence", post(evidence::batch))
        .route("/api/v1/internal/end-events", get(end_events::list))
        .route("/api/v1/internal/start-results", get(sync::list))
        .route("/api/v1/internal/card-events", get(cards::list))
        .route(
            "/api/v1/internal/card-events/decide-begin",
            post(cards::begin),
        )
        .route(
            "/api/v1/internal/card-events/decide-finish",
            post(cards::finish),
        )
        .route("/api/v1/internal/card-events/advance", post(cards::advance))
        .route("/api/v1/internal/cards/reply", post(cards::reply))
        .route("/api/v1/internal/ports/resolve", get(cards::port))
        .route("/api/v1/internal/charge-orders/start", post(start::request))
        .route("/api/v1/internal/charge-orders/stop", post(stop::request))
        .route(
            "/api/v1/internal/charge-orders/{order_no}/compensate",
            post(compensation::request),
        )
        .route(
            "/api/v1/internal/start-results/mark-reported",
            post(sync::mark),
        )
        .route(
            "/api/v1/internal/charge-commands/by-order/{order_id}",
            get(sync::by_order),
        )
        .route("/api/v1/internal/sync-deliveries/defer", post(sync::defer))
        .route(
            "/api/v1/internal/charge-end-deliveries/freeze",
            post(settlement::freeze),
        )
        .route(
            "/api/v1/internal/device-events/mark-processed",
            post(settlement::mark),
        )
        .route("/api/v1/internal/ports/release", post(settlement::release))
        .route(
            "/api/v1/internal/devices/{device_id}/meter-samples",
            get(end_events::meter),
        )
        .route("/api/v1/internal/scan/resolve", get(status::scan))
        .route("/api/v1/internal/device-summaries", get(status::summaries))
        .route(
            "/api/v1/internal/devices/provision",
            post(provision::request).layer(DefaultBodyLimit::max(64 << 10)),
        )
        .route(
            "/api/v1/internal/vendors",
            get(vendors::list)
                .post(vendors::create)
                .layer(DefaultBodyLimit::max(16 << 10)),
        )
        .route(
            "/api/v1/internal/vendors/{id}",
            get(vendors::get)
                .put(vendors::update)
                .layer(DefaultBodyLimit::max(16 << 10)),
        )
        .route("/api/v1/internal/device-sessions", get(sessions::list))
        .route("/api/v1/internal/device-faults", get(faults::list))
        .route(
            "/api/v1/internal/device-faults/mark-processed",
            post(faults::mark),
        )
        .route(
            "/api/v1/internal/devices/{device_id}/latest-heartbeat",
            get(faults::latest),
        )
        .route(
            "/api/v1/internal/device-sessions/cleanup-idle",
            post(sessions::cleanup),
        )
        .route_layer(middleware::from_fn_with_state(expected, authenticate))
        .with_state(pool)
        .layer(Extension(latest))
        .layer(Extension(registry))
        .layer(Extension(central))
        .fallback(async |Extension(id): Extension<RequestId>| {
            respond(
                &id,
                StatusCode::NOT_FOUND,
                1004,
                "接口尚未提供，请确认服务版本",
                Value::Null,
            )
        })
        .method_not_allowed_fallback(async |Extension(id): Extension<RequestId>| {
            respond(
                &id,
                StatusCode::METHOD_NOT_ALLOWED,
                1006,
                "请求方法不支持",
                Value::Null,
            )
        })
        .layer(middleware::from_fn(trace))
}

async fn diagnostics(
    State(pool): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    Extension(scanners): Extension<Arc<ops::Scanners>>,
) -> Response {
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        ops::diagnostics(&pool, &scanners).await,
    )
}

/// 使用固定长度摘要与恒定时间比较校验服务令牌。请求凭据不进入日志。
async fn authenticate(State(expected): State<[u8; 32]>, request: Request, next: Next) -> Response {
    let provided = request
        .headers()
        .get("x-service-token")
        .map_or(&[][..], HeaderValue::as_bytes);
    let actual: [u8; 32] = Sha256::digest(provided).into();
    if !bool::from(expected.ct_eq(&actual)) {
        let id = request
            .extensions()
            .get::<RequestId>()
            .expect("请求编号由外层中间件写入");
        return respond(
            id,
            StatusCode::UNAUTHORIZED,
            1001,
            "service token invalid",
            Value::Null,
        );
    }
    next.run(request).await
}

/// 保留有效的来访请求编号，否则生成 128 位随机编号。
async fn trace(mut request: Request, next: Next) -> Response {
    let incoming = request
        .headers()
        .get("x-request-id")
        .and_then(|value| value.to_str().ok())
        .map(str::trim)
        .filter(|id| {
            !id.is_empty()
                && id.len() <= 128
                && id
                    .bytes()
                    .all(|c| c.is_ascii_alphanumeric() || c == b'-' || c == b'_')
        });
    let id = match incoming {
        Some(id) => id.to_owned(),
        None => {
            let mut random = [0; 16];
            if getrandom::fill(&mut random).is_err() {
                return StatusCode::INTERNAL_SERVER_ERROR.into_response();
            }
            hex::encode(random)
        }
    };
    request.extensions_mut().insert(RequestId(id.clone()));
    let mut response = next.run(request).await;
    response.headers_mut().insert(
        "x-request-id",
        HeaderValue::try_from(id).expect("请求编号只含允许的 ASCII 字符"),
    );
    response
}

/// 输出统一 JSON 信封并禁止缓存。
fn respond<T: Serialize>(
    id: &RequestId,
    status: StatusCode,
    code: u16,
    message: &str,
    data: T,
) -> Response {
    let body = Envelope {
        code,
        message,
        data,
        request_id: &id.0,
        trace_id: &id.0,
    };
    (status, [(header::CACHE_CONTROL, "no-store")], Json(body)).into_response()
}

/// 保留原 URL 顺序，读取单值参数时返回首个值。
struct Parameters<'a>(Vec<(Cow<'a, str>, Cow<'a, str>)>);

impl<'a> Parameters<'a> {
    fn new(raw: Option<&'a str>) -> Self {
        Self(form_urlencoded::parse(raw.unwrap_or_default().as_bytes()).collect())
    }

    fn first(&self, key: &str) -> Option<&str> {
        self.0
            .iter()
            .find(|(name, _)| name == key)
            .map(|(_, value)| value.as_ref())
    }

    fn values<'b>(&'b self, key: &'b str) -> impl Iterator<Item = &'b str> + 'b {
        self.0
            .iter()
            .filter(move |(name, _)| name == key)
            .map(|(_, value)| value.as_ref())
    }
}

/// ID 按无符号十进制解析，不接受符号与空白。
fn unsigned(input: &str) -> Option<u64> {
    if input.bytes().all(|byte| byte.is_ascii_digit()) {
        input.parse().ok()
    } else {
        None
    }
}

/// 将带时区的查询边界转换为数据库使用的 UTC 时间。
fn sql_time(at: OffsetDateTime) -> PrimitiveDateTime {
    let at = at.to_offset(UtcOffset::UTC);
    PrimitiveDateTime::new(at.date(), at.time())
}

/// 从已受 Axum 大小限制的内容读取内部 JSON 载荷。
fn decode_json<T: DeserializeOwned>(input: Result<Bytes, BytesRejection>) -> Option<T> {
    input
        .ok()
        .and_then(|body| serde_json::from_slice(&body).ok())
}
