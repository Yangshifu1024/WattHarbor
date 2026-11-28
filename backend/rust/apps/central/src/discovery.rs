//! 匿名扫码解析。Gateway 提供物理状态，Central 核对设备运营状态。

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{DefaultBodyLimit, State, rejection::BytesRejection},
    http::StatusCode,
    response::Response,
    routing::post,
};
use backend_infra::{
    http::{RequestId, bad_request, respond},
    service_client::Client,
};
use reqwest::{Method, Url};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sqlx::MySqlPool;

#[derive(Clone)]
pub struct Discovery {
    db: MySqlPool,
    gateway: Option<Client>,
}

#[derive(Deserialize, Serialize)]
pub(crate) struct Scan {
    pub kind: String,
    pub device_id: String,
    pub station_id: u64,
    #[serde(default)]
    pub device_status: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub port: Option<Port>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub ports: Vec<Port>,
}

#[derive(Deserialize, Serialize)]
pub(crate) struct Port {
    pub port_id: String,
    pub device_id: String,
    pub port_no: u8,
    pub port_status: String,
    pub online: bool,
    pub available: bool,
    #[serde(default)]
    pub device_status: String,
}

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("扫码编码不存在")]
    NotFound,
    #[error("Gateway 扫码服务尚未配置")]
    NoGateway,
    #[error("读取设备物理状态失败")]
    Gateway(#[from] anyhow::Error),
    #[error("读取设备运营状态失败")]
    Storage(#[from] sqlx::Error),
}

impl Discovery {
    pub fn new(db: MySqlPool, gateway: Option<Client>) -> Self {
        Self { db, gateway }
    }

    pub fn router(&self) -> Router {
        Router::new()
            .route("/api/v1/user/scan/resolve", post(resolve))
            .route("/api/v1/user/scan/port", post(port))
            .layer(DefaultBodyLimit::max(8 << 10))
            .with_state(self.clone())
    }

    /// 只从内网 Gateway 读取连接和端口。后台停用只限制可用性，保留设备物理状态。
    pub(crate) async fn lookup(&self, code: &str) -> Result<Scan, Error> {
        let gateway = self.gateway.as_ref().ok_or(Error::NoGateway)?;
        let request = gateway
            .request(Method::GET, &["api", "v1", "internal", "scan", "resolve"])
            .query(&[("code", code)]);
        let response = Client::send(request).await?;
        if response.status() == StatusCode::NOT_FOUND {
            return Err(Error::NotFound);
        }
        let mut scan: Scan = Client::bounded_json(response, StatusCode::OK, 64 << 10).await?;
        if scan.device_id.is_empty() {
            return Err(anyhow::anyhow!("Gateway 扫码结果缺少设备编号").into());
        }
        let status: String = sqlx::query_scalar(
            "SELECT CAST(status AS CHAR) FROM device_meta WHERE live_device_id = ?",
        )
        .bind(&scan.device_id)
        .fetch_one(&self.db)
        .await?;
        for port in scan.port.iter_mut().chain(&mut scan.ports) {
            port.device_status.clone_from(&status);
            port.available &= status == "enabled";
        }
        scan.device_status = status;
        Ok(scan)
    }
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Request {
    code: String,
    port_id: String,
}

fn input(body: Result<Bytes, BytesRejection>) -> Option<Request> {
    serde_json::from_slice(&body.ok()?).ok()
}

async fn resolve(
    State(service): State<Discovery>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let Some(request) = input(body) else {
        return bad_request(&id, "invalid scan request", &[]);
    };
    let Some(code) = canonical_code(&request.code) else {
        return bad_request(&id, "invalid scan code", &[]);
    };
    match service.lookup(&code).await {
        Ok(scan) => respond(&id, StatusCode::OK, 0, "ok", scan),
        Err(error) => failed(&id, error),
    }
}

async fn port(
    State(service): State<Discovery>,
    Extension(id): Extension<RequestId>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let Some(request) = input(body) else {
        return bad_request(&id, "invalid scan request", &[]);
    };
    if !code_valid(&request.port_id) {
        return bad_request(&id, "invalid scan code", &[]);
    }
    match service.lookup(&request.port_id).await {
        Ok(Scan {
            kind,
            port: Some(port),
            ..
        }) if kind == "port" => respond(&id, StatusCode::OK, 0, "ok", port),
        Ok(_) => respond(
            &id,
            StatusCode::NOT_FOUND,
            1004,
            "port not found",
            Value::Null,
        ),
        Err(error) => failed(&id, error),
    }
}

fn failed(id: &RequestId, error: Error) -> Response {
    if matches!(error, Error::NotFound) {
        respond(
            id,
            StatusCode::NOT_FOUND,
            1004,
            "scan code not found",
            Value::Null,
        )
    } else {
        tracing::warn!(%error, "设备扫码未完成");
        respond(
            id,
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "device lookup unavailable",
            Value::Null,
        )
    }
}

pub(crate) fn code_valid(code: &str) -> bool {
    (1..=64).contains(&code.len())
        && code
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'_' | b':' | b'-'))
}

/// 二维码链接只用于提取参数，设备查询仍访问既定内网 Gateway。
fn canonical_code(raw: &str) -> Option<String> {
    if code_valid(raw) {
        return Some(raw.to_owned());
    }
    if raw.len() > 2048 || raw.contains(['\0', '\r', '\n', '\t']) || raw.trim() != raw {
        return None;
    }
    let url = Url::parse(raw).ok()?;
    if url.scheme() != "https"
        || url.host().is_none()
        || !url.username().is_empty()
        || url.password().is_some()
        || url.fragment().is_some_and(|part| !part.is_empty())
    {
        return None;
    }
    // URL 库将空用户名规整掉。仍拒绝 https://@host 这种带用户段的二维码。
    let (_, authority) = raw.split_once("://")?;
    if authority.split(['/', '?', '#']).next()?.contains('@') {
        return None;
    }
    let mut codes = url.query_pairs().filter(|(name, _)| name == "code");
    let (_, code) = codes.next()?;
    (codes.next().is_none() && code_valid(&code)).then(|| code.into_owned())
}
