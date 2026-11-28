//! Central 管理后台厂商权限和数据范围，Gateway 持有厂商事务。

use std::{net::SocketAddr, time::Duration};

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{MethodRouter, get, put},
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
    service_client::Client,
};
use reqwest::{Method, RequestBuilder};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use serde_json::{Value, json};
use time::OffsetDateTime;
use tokio::time::timeout;

use super::{
    Service, bad_request, client_ip, failure, require_permission,
    resource::{path_id, resource_input},
};
use crate::{
    audit::{self, Actor, Change},
    paging,
    scope::DataScope,
};

const PATH: &[&str] = &["api", "v1", "internal", "vendors"];
const CREATE_RESTRICTED: &str = "创建厂商需要不受厂商数据范围限制的账号";

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/vendors", list(false).post(create))
        .route("/api/v1/admin/vendors/{id}", put(update).get(detail))
        .route("/api/v1/admin/vendor-options", list(true))
}

#[derive(Deserialize, Serialize)]
pub(super) struct Vendor {
    id: u64,
    vendor_code: String,
    vendor_name: String,
    pub(super) adapter_class: String,
    pub(super) protocol: String,
    pub(super) status: String,
    #[serde(default, with = "time::serde::rfc3339::option")]
    enabled_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339")]
    updated_at: OffsetDateTime,
}

impl Vendor {
    fn valid(&self) -> bool {
        self.id > 0
            && !self.vendor_code.is_empty()
            && !self.vendor_name.is_empty()
            && !self.adapter_class.is_empty()
            && !self.protocol.is_empty()
            && matches!(self.status.as_str(), "enabled" | "disabled")
    }
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    #[serde(skip_serializing_if = "Option::is_none")]
    vendor_code: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    vendor_name: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    adapter_class: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    protocol: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    status: Option<String>,
}

#[derive(Deserialize)]
struct Page {
    items: Option<Vec<Vendor>>,
    total: i64,
    page: u32,
    page_size: u32,
}

fn list(options: bool) -> MethodRouter<Service> {
    get(
        move |State(service): State<Service>,
              Extension(id): Extension<RequestId>,
              headers: HeaderMap,
              RawQuery(raw): RawQuery| async move {
            let permission = if options {
                "device.import"
            } else {
                "vendor.read"
            };
            let profile = match require_permission(&service, &headers, permission).await {
                Ok(profile) => profile,
                Err(cause) => return failure(&id, cause),
            };
            let raw = raw.as_deref().unwrap_or_default();
            let page = match paging::read_limit(raw, 20, 1_000_000) {
                Ok(page) => page,
                Err(message) => return bad_request(&id, message),
            };
            let keyword = paging::query(raw, "keyword").unwrap_or_default();
            let status = paging::query(raw, "status").unwrap_or_default();
            if keyword.trim().chars().count() > 128
                || !matches!(status.as_ref(), "" | "enabled" | "disabled")
            {
                return bad_request(&id, "关键词过长或状态无效");
            }
            let scope = match DataScope::read(&service.db, profile.id).await {
                Ok(scope) => scope,
                Err(cause) => return scope_failure(&id, cause),
            };
            let Some(gateway) = service.gateway.as_ref() else {
                return unavailable(&id);
            };
            let mut request = gateway.request(Method::GET, PATH).query(&[
                ("page", page.number.to_string()),
                ("page_size", page.size.to_string()),
                ("keyword", keyword.trim().into()),
                ("status", if options { "enabled" } else { &status }.into()),
            ]);
            if !scope.vendor_ids().is_empty() {
                let ids: Vec<_> = scope.vendor_ids().iter().map(u64::to_string).collect();
                request = request.query(&[("ids", ids.join(","))]);
            }
            let page: Page = match call(request, &id).await {
                Ok(page) => page,
                Err(cause) => return cause.response(&id),
            };
            let items = page.items.unwrap_or_default();
            if page.page == 0
                || !(1..=100).contains(&page.page_size)
                || page.total < items.len() as i64
                || items.iter().any(|row| {
                    !row.valid()
                        || !scope.allows_vendor(row.id)
                        || options && row.status != "enabled"
                })
            {
                return unavailable(&id);
            }
            let mut permissions = profile.permissions;
            if !scope.vendor_ids().is_empty() {
                permissions.retain(|permission| permission != "vendor.create");
            }
            respond(
                &id,
                StatusCode::OK,
                0,
                "ok",
                json!({
                    "items":items,"total":page.total,"page":page.page,"page_size":page.page_size,
                    "permissions":permissions,
                }),
            )
        },
    )
}

async fn detail(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let profile = match require_permission(&service, &headers, "vendor.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(vendor) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let scope = match DataScope::read(&service.db, profile.id).await {
        Ok(scope) => scope,
        Err(cause) => return scope_failure(&id, cause),
    };
    if !scope.allows_vendor(vendor) {
        return invisible(&id);
    }
    let Some(gateway) = service.gateway.as_ref() else {
        return unavailable(&id);
    };
    match get_vendor(gateway, &id, vendor).await {
        Ok(row) => respond(&id, StatusCode::OK, 0, "ok", row),
        Err(cause) => cause.response(&id),
    }
}

async fn create(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    save(service, id, peer, headers, None, body).await
}

async fn update(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    save(service, id, peer, headers, Some(path), body).await
}

async fn save(
    service: Service,
    id: RequestId,
    peer: SocketAddr,
    headers: HeaderMap,
    path: Option<Result<Path<String>, PathRejection>>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let permission = if path.is_some() {
        "vendor.update"
    } else {
        "vendor.create"
    };
    let profile = match require_permission(&service, &headers, permission).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let vendor = match path {
        Some(path) => match path_id(path) {
            Some(vendor) => Some(vendor),
            None => return bad_request(&id, "ID 必须为正整数"),
        },
        None => None,
    };
    let scope = match DataScope::read(&service.db, profile.id).await {
        Ok(scope) => scope,
        Err(cause) => return scope_failure(&id, cause),
    };
    if let Some(vendor) = vendor {
        if !scope.allows_vendor(vendor) {
            return invisible(&id);
        }
    } else if !scope.vendor_ids().is_empty() {
        return respond(
            &id,
            StatusCode::FORBIDDEN,
            1003,
            CREATE_RESTRICTED,
            Value::Null,
        );
    }
    let input: Input = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let Some(gateway) = service.gateway.as_ref() else {
        return unavailable(&id);
    };
    let (request, action, before) = if let Some(vendor) = vendor {
        let original = match get_vendor(gateway, &id, vendor).await {
            Ok(original) => original,
            Err(cause) => return cause.response(&id),
        };
        (
            vendor_request(gateway, Method::PUT, vendor),
            "update",
            json!(original),
        )
    } else {
        (gateway.request(Method::POST, PATH), "create", Value::Null)
    };
    let row: Vendor = match call(request.json(&input), &id).await {
        Ok(row) => row,
        Err(cause) => return cause.response(&id),
    };
    if !row.valid() || vendor.is_some_and(|id| id != row.id) {
        return unavailable(&id);
    }
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    // Gateway 已提交厂商事务，中央审计失败保留其已确认结果。
    let recorded = timeout(Duration::from_secs(2), async {
        let mut tx = begin_read_committed(&service.db).await?;
        audit::append(
            &mut tx,
            &Actor {
                id: profile.id,
                username: &profile.username,
                client_ip: &ip,
            },
            Change {
                module: "vendor",
                action,
                target_id: row.id,
                request_id: id.as_str(),
                before,
                after: json!(row),
            },
        )
        .await?;
        tx.commit().await
    })
    .await;
    if !matches!(recorded, Ok(Ok(()))) {
        tracing::warn!(vendor_id = row.id, action, "厂商变更已确认，中央审计未保存");
    }
    respond(&id, StatusCode::OK, 0, "ok", row)
}

fn vendor_request(gateway: &Client, method: Method, vendor: u64) -> RequestBuilder {
    let number = vendor.to_string();
    gateway.request(method, &["api", "v1", "internal", "vendors", &number])
}

pub(super) async fn get_vendor(
    gateway: &Client,
    id: &RequestId,
    vendor: u64,
) -> Result<Vendor, RemoteError> {
    let row: Vendor = call(vendor_request(gateway, Method::GET, vendor), id).await?;
    if !row.valid() || row.id != vendor {
        return Err(RemoteError::Unavailable);
    }
    Ok(row)
}

#[derive(Deserialize)]
struct Wire<T> {
    code: u16,
    #[serde(default)]
    message: String,
    data: Option<T>,
}

pub(super) enum RemoteError {
    Business(StatusCode, u16, String),
    Unavailable,
}

impl RemoteError {
    pub(super) fn response(self, id: &RequestId) -> Response {
        match self {
            Self::Business(status, code, message) => {
                respond(id, status, code, &message, Value::Null)
            }
            Self::Unavailable => unavailable(id),
        }
    }
}

async fn call<T: DeserializeOwned>(
    request: RequestBuilder,
    id: &RequestId,
) -> Result<T, RemoteError> {
    let response = Client::send(request.header("X-Request-ID", id.as_str()))
        .await
        .map_err(|_| RemoteError::Unavailable)?;
    let status = response.status();
    let wire: Wire<T> = Client::bounded_decode(response, 1 << 20)
        .await
        .map_err(|_| RemoteError::Unavailable)?;
    if status == StatusCode::OK && wire.code == 0 {
        return wire.data.ok_or(RemoteError::Unavailable);
    }
    if matches!(
        status,
        StatusCode::BAD_REQUEST | StatusCode::NOT_FOUND | StatusCode::CONFLICT
    ) && wire.code != 0
        && !wire.message.is_empty()
    {
        return Err(RemoteError::Business(status, wire.code, wire.message));
    }
    Err(RemoteError::Unavailable)
}

fn unavailable(id: &RequestId) -> Response {
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "厂商服务暂时不可用，请稍后重试",
        Value::Null,
    )
}

fn invisible(id: &RequestId) -> Response {
    respond(
        id,
        StatusCode::NOT_FOUND,
        1004,
        "厂商不存在或不在数据范围内",
        Value::Null,
    )
}

fn scope_failure(id: &RequestId, cause: sqlx::Error) -> Response {
    tracing::warn!(%cause,"读取当前厂商范围失败");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "数据暂时无法读取或保存，请稍后重试",
        Value::Null,
    )
}
