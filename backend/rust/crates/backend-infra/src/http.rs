//! 公开与内网 HTTP 共用请求编号、响应信封和服务令牌保护。

use axum::{
    Json,
    extract::{Request, State},
    http::{HeaderValue, StatusCode, header},
    middleware::Next,
    response::{IntoResponse, Response},
};
use serde::Serialize;
use serde_json::Value;
use sha2::{Digest, Sha256};
use subtle::ConstantTimeEq;

/// 可回传给调用方的请求编号，沿用 Go 的允许字符和长度。
#[derive(Clone)]
pub struct RequestId(String);

impl RequestId {
    /// 返回已由外层中间件校验的请求标识。
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

/// 现有内部 JSON 信封，保留业务码、数据和同源请求编号。
#[derive(Serialize)]
struct Envelope<'a, T> {
    code: u16,
    message: &'a str,
    data: T,
    request_id: &'a str,
    trace_id: &'a str,
    #[serde(skip_serializing_if = "<[FieldError]>::is_empty")]
    errors: &'a [FieldError<'a>],
}

/// 对外记录未通过校验的字段和客户端可识别的规则。
#[derive(Serialize)]
pub struct FieldError<'a> {
    pub field: &'a str,
    pub rule: &'a str,
}

/// 根据配置生成固定长度的服务令牌摘要，供内网路由鉴权。
pub fn token_digest(token: &str) -> [u8; 32] {
    Sha256::digest(token.as_bytes()).into()
}

/// 使用固定长度摘要与恒定时间比较校验服务令牌。请求凭据不进入日志。
pub async fn authenticate(
    State(expected): State<[u8; 32]>,
    request: Request,
    next: Next,
) -> Response {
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
pub async fn trace(mut request: Request, next: Next) -> Response {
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
pub fn respond<T: Serialize>(
    id: &RequestId,
    status: StatusCode,
    code: u16,
    message: &str,
    data: T,
) -> Response {
    respond_with_fields(id, status, code, message, data, &[])
}

/// 保留 Go 公开接口的逐字段错误格式。
pub fn bad_request(id: &RequestId, message: &str, errors: &[FieldError<'_>]) -> Response {
    respond_with_fields(
        id,
        StatusCode::BAD_REQUEST,
        1005,
        message,
        Value::Null,
        errors,
    )
}

fn respond_with_fields<T: Serialize>(
    id: &RequestId,
    status: StatusCode,
    code: u16,
    message: &str,
    data: T,
    errors: &[FieldError<'_>],
) -> Response {
    let body = Envelope {
        code,
        message,
        data,
        request_id: &id.0,
        trace_id: &id.0,
        errors,
    };
    (status, [(header::CACHE_CONTROL, "no-store")], Json(body)).into_response()
}
