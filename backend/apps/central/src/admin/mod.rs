//! 管理员登录、二次验证和实时认证。

mod accounts;
mod activities;
mod alerts;
mod announcements;
mod audit_log;
mod coupons;
mod credentials;
mod dashboard;
mod device_imports;
mod devices;
mod diagnostics;
mod exports;
mod faults;
mod feedback;
mod invoices;
mod meter_reviews;
mod mfa_settings;
mod online_cards;
mod order_events;
mod orders;
mod payment_orders;
mod pricing;
mod refunds;
mod repo;
mod resource;
mod roles;
mod sessions;
mod stations;
mod users;
mod vendors;
mod wallet_risk;

use std::{
    net::{IpAddr, SocketAddr},
    sync::Arc,
};

use anyhow::ensure;
use axum::{
    Extension, Router,
    body::Bytes,
    extract::{ConnectInfo, DefaultBodyLimit, State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode, header},
    response::Response,
    routing::{get, post},
};
use backend_infra::{
    diagnostics::Scanners,
    http::{RequestId, respond},
    service_client::Client,
};
use ipnet::IpNet;
use redis::aio::ConnectionManager;
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use serde_json::{Value, json};
use sqlx::MySqlPool;
use tokio_util::task::TaskTracker;

pub(crate) use self::diagnostics::local as local_diagnostics;
pub(crate) use self::exports::{Directory as ExportDirectory, run_cleanup as run_export_cleanup};
pub(crate) use self::repo::has_finance_permission;

use self::credentials::Passwords;
use self::resource::resource_input;
use crate::{
    jwt::{ADMIN_ACCESS_SECONDS, Jwt, Kind},
    session,
};

#[derive(Debug, thiserror::Error)]
enum Error {
    #[error("后台凭据无效")]
    Credentials,
    #[error("账号已锁定")]
    Locked,
    #[error("动态验证码无效")]
    InvalidTotp,
    #[error("动态验证码已消费")]
    UsedTotp,
    #[error("登录挑战无效")]
    Challenge,
    #[error("认证请求过于频繁")]
    Rate,
    #[error("安全设置请求过于频繁")]
    SettingsRate,
    #[error("安全设置租锁已占用")]
    SettingsBusy,
    #[error("安全设置校验失败")]
    SettingsProof,
    #[error("安全设置状态已变化")]
    SettingsState,
    #[error("安全设置待确认记录无效")]
    SettingsPending,
    #[error("安全设置暂不可用")]
    SettingsUnavailable,
    #[error("当前管理员缺少所需权限")]
    Permission,
    #[error("后台账号查询失败")]
    Database(#[from] sqlx::Error),
    #[error("后台 Redis 失败")]
    Redis(#[from] redis::RedisError),
    #[error("后台会话失败")]
    Session(#[from] session::Error),
    #[error("后台认证记录无效")]
    Json(#[from] serde_json::Error),
    #[error("后台口令运算失败")]
    Blocking,
    #[error("后台访问令牌签发失败")]
    Signing,
}

#[derive(Clone)]
struct Service {
    db: MySqlPool,
    cache: ConnectionManager,
    jwt: Arc<Jwt>,
    passwords: Passwords,
    trusted: Arc<[IpNet]>,
    tasks: TaskTracker,
    gateway: Option<Client>,
    scanners: Arc<Scanners>,
}

/// 沿用现有启动配置，账号表含有效记录时保留原有凭据。
pub async fn bootstrap(
    db: &MySqlPool,
    username: Option<String>,
    password: Option<String>,
) -> anyhow::Result<()> {
    let username = username.unwrap_or_default();
    let password = password.unwrap_or_default();
    if username.is_empty() && password.is_empty() {
        return Ok(());
    }
    ensure!(
        !username.is_empty() && username.len() <= 64 && (12..=72).contains(&password.len()),
        "后台初始化需要用户名和 12 至 72 字节密码"
    );
    let hash = Passwords::default().hash(password).await?;
    repo::bootstrap(db, &username, &hash).await?;
    Ok(())
}

pub fn router(
    db: MySqlPool,
    cache: ConnectionManager,
    jwt: Arc<Jwt>,
    trusted: Vec<IpNet>,
    tasks: TaskTracker,
    gateway: Option<Client>,
    scanners: Arc<Scanners>,
) -> Router {
    Router::new()
        .route("/api/v1/admin/auth/login", post(login))
        .route("/api/v1/admin/auth/mfa", post(verify_mfa))
        .route("/api/v1/admin/auth/refresh", post(refresh))
        .route("/api/v1/admin/auth/me", get(me))
        .route("/api/v1/admin/auth/logout", post(logout))
        .route("/api/v1/admin/auth/change-password", post(change_password))
        .route("/api/v1/admin/auth/mfa-settings", post(mfa_settings::set))
        .merge(accounts::routes())
        .merge(invoices::routes())
        .merge(announcements::routes())
        .merge(feedback::routes())
        .merge(faults::routes())
        .merge(roles::routes())
        .merge(users::routes())
        .merge(order_events::routes())
        .merge(orders::routes())
        .merge(refunds::routes())
        .merge(meter_reviews::routes())
        .merge(vendors::routes())
        .merge(stations::routes())
        .merge(devices::routes())
        .merge(device_imports::routes())
        .merge(pricing::routes())
        .merge(coupons::routes())
        .merge(activities::routes())
        .merge(alerts::routes())
        .merge(exports::routes())
        .route("/api/v1/admin/dashboard", get(dashboard::read))
        .route("/api/v1/admin/audit-logs", get(audit_log::list))
        .route("/api/v1/admin/diagnostics", get(diagnostics::read))
        .route("/api/v1/admin/payment-orders", get(payment_orders::list))
        .route("/api/v1/admin/online-cards", get(online_cards::list))
        .route("/api/v1/admin/online-cards/bind", post(online_cards::bind))
        .route(
            "/api/v1/admin/online-cards/{id}/status",
            post(online_cards::change),
        )
        .route("/api/v1/admin/billing/wallet-risks", get(wallet_risk::list))
        .route(
            "/api/v1/admin/billing/wallet-risks/{request_id}/review",
            post(wallet_risk::review),
        )
        .route(
            "/api/v1/admin/billing/wallet-risks/{request_id}/release",
            post(wallet_risk::release),
        )
        .layer(DefaultBodyLimit::max(64 << 10))
        .with_state(Service {
            db,
            cache,
            jwt,
            passwords: Passwords::default(),
            trusted: trusted.into(),
            tasks,
            gateway,
            scanners,
        })
}

#[derive(Serialize)]
struct AccessReply {
    #[serde(flatten)]
    profile: repo::Profile,
    token: String,
    access_token: String,
    refresh_token: String,
    expires_in: i64,
}

#[derive(Deserialize)]
struct LoginRequest {
    username: String,
    password: String,
}

async fn login(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    if let Err(error) = sessions::check_rate(&service.cache, &ip).await {
        return failure(&id, error);
    }
    let Some(request) =
        decode::<LoginRequest>(body).filter(|r| fits(&r.username, 64) && fits(&r.password, 72))
    else {
        return bad_request(&id, "请输入用户名和密码");
    };
    let login = match repo::login(
        &service.db,
        &service.passwords,
        &request.username,
        request.password,
        &ip,
    )
    .await
    {
        Ok(result) => result,
        Err(error) => return failure(&id, error),
    };
    if login.mfa_required {
        return match sessions::begin_mfa(&service.cache, &login.identity).await {
            Ok(challenge) => respond(
                &id,
                StatusCode::OK,
                0,
                "ok",
                json!({"mfa_required":true, "mfa_challenge":challenge}),
            ),
            Err(error) => failure(&id, error),
        };
    }
    token_response(&id, complete_login(&service, &login.identity).await)
}

#[derive(Deserialize)]
struct MfaRequest {
    mfa_challenge: String,
    code: String,
}

async fn verify_mfa(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    if let Err(error) = sessions::check_rate(&service.cache, &ip).await {
        return failure(&id, error);
    }
    let Some(request) =
        decode::<MfaRequest>(body).filter(|r| fits(&r.mfa_challenge, 128) && fits(&r.code, 16))
    else {
        return bad_request(&id, "请输入验证码");
    };
    let result = async {
        let challenge = sessions::resolve_mfa(&service.cache, &request.mfa_challenge).await?;
        let identity = repo::complete_mfa(
            &service.db,
            &challenge.identity,
            &request.code,
            &ip,
            sessions::consume_mfa(&service.cache, &challenge),
        )
        .await?;
        complete_login(&service, &identity).await
    }
    .await;
    token_response(&id, result)
}

#[derive(Deserialize)]
struct RefreshRequest {
    refresh_token: String,
}

async fn refresh(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    if let Err(error) = sessions::check_rate(&service.cache, &ip).await {
        return failure(&id, error);
    }
    let Some(request) = decode::<RefreshRequest>(body).filter(|r| fits(&r.refresh_token, 256))
    else {
        return bad_request(&id, "invalid refresh token");
    };
    let rotated = match sessions::rotate(&service.cache, &request.refresh_token).await {
        Ok(result) => result,
        Err(error) => return failure(&id, error),
    };
    let profile = match profile_for(&service, &rotated.record).await {
        Ok(profile) => profile,
        Err(error) => {
            sessions::revoke(&service.cache, &rotated.refresh).await;
            return failure(&id, error);
        }
    };
    token_response(
        &id,
        issue(&service, profile, &rotated.sid, rotated.refresh).await,
    )
}

async fn profile_for(
    service: &Service,
    identity: &sessions::Identity,
) -> Result<repo::Profile, Error> {
    let profile = repo::profile(&service.db, identity.uid.0).await?;
    if profile.auth_version != identity.version.0 {
        return Err(Error::Credentials);
    }
    Ok(profile)
}

async fn complete_login(
    service: &Service,
    identity: &sessions::Identity,
) -> Result<AccessReply, Error> {
    let profile = profile_for(service, identity).await?;
    let (sid, refresh) = sessions::create(&service.cache, identity).await?;
    issue(service, profile, &sid, refresh).await
}

async fn issue(
    service: &Service,
    profile: repo::Profile,
    sid: &str,
    refresh: String,
) -> Result<AccessReply, Error> {
    match service.jwt.sign_admin(profile.id, profile.role_id, sid) {
        Ok(token) => Ok(AccessReply {
            profile,
            token: token.clone(),
            access_token: token,
            refresh_token: refresh,
            expires_in: ADMIN_ACCESS_SECONDS,
        }),
        Err(_) => {
            sessions::revoke(&service.cache, &refresh).await;
            Err(Error::Signing)
        }
    }
}

async fn me(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    match authenticate(&service, &headers).await {
        Ok((profile, _)) => respond(&id, StatusCode::OK, 0, "ok", profile),
        Err(error) => failure(&id, error),
    }
}

async fn logout(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let (_, sid) = match authenticate(&service, &headers).await {
        Ok(result) => result,
        Err(error) => return failure(&id, error),
    };
    match sessions::logout(&service.cache, &sid).await {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", json!({"revoked":true})),
        Err(error) => failure(&id, error),
    }
}

#[derive(Deserialize)]
struct ChangePasswordRequest {
    old_password: String,
    new_password: String,
}

async fn change_password(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let (profile, _) = match authenticate(&service, &headers).await {
        Ok(result) => result,
        Err(error) => return failure(&id, error),
    };
    let Some(request) = decode::<ChangePasswordRequest>(body).filter(|r| {
        fits(&r.old_password, 72)
            && r.new_password.chars().count() >= 12
            && (12..=72).contains(&r.new_password.len())
            && r.old_password != r.new_password
    }) else {
        return bad_request(&id, "新密码须与旧密码不同且长度为 12–72 字节");
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    match repo::change_password(
        &service.db,
        &service.passwords,
        &profile,
        request.old_password,
        request.new_password,
        &ip,
    )
    .await
    {
        Ok(()) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"changed":true,"sessions_revoked":true}),
        ),
        Err(error) => change_password_failure(&id, error),
    }
}

/// 管理员的权限以当前 MySQL 账号、角色和 Redis 会话版本为准。
async fn authenticate(
    service: &Service,
    headers: &HeaderMap,
) -> Result<(repo::Profile, String), Error> {
    let token = headers
        .get(header::AUTHORIZATION)
        .and_then(|value| value.to_str().ok())
        .and_then(|value| value.strip_prefix("Bearer "))
        .ok_or(Error::Credentials)?;
    let (admin, sid) = service
        .jwt
        .verify(token, Kind::Admin)
        .ok_or(Error::Credentials)?;
    if !sessions::exists(&service.cache, &sid).await? {
        return Err(Error::Credentials);
    }
    let profile = repo::profile(&service.db, admin).await?;
    if !sessions::matches(&service.cache, &sid, profile.id, profile.auth_version).await? {
        return Err(Error::Credentials);
    }
    Ok((profile, sid))
}

async fn require_permission(
    service: &Service,
    headers: &HeaderMap,
    permission: &str,
) -> Result<repo::Profile, Error> {
    let (profile, _) = authenticate(service, headers).await?;
    if !profile.permits(permission) {
        return Err(Error::Permission);
    }
    Ok(profile)
}

fn fits(value: &str, max: usize) -> bool {
    !value.is_empty() && value.chars().count() <= max
}

fn decode<T: DeserializeOwned>(body: Result<Bytes, BytesRejection>) -> Option<T> {
    body.ok()
        .and_then(|bytes| serde_json::from_slice(&bytes).ok())
}

fn token_response(id: &RequestId, reply: Result<AccessReply, Error>) -> Response {
    match reply {
        Ok(reply) => respond(id, StatusCode::OK, 0, "ok", reply),
        Err(error) => failure(id, error),
    }
}

fn bad_request(id: &RequestId, message: &str) -> Response {
    respond(id, StatusCode::BAD_REQUEST, 1005, message, Value::Null)
}

/// 自助修改密码专用错误映射：旧密码验证失败返回 400/1002，与会话失效的 401/1001 严格区分。
fn change_password_failure_detail(error: &Error) -> Option<(StatusCode, u16, &'static str)> {
    match error {
        Error::SettingsProof => Some((StatusCode::BAD_REQUEST, 1002, "当前密码不正确")),
        _ => None,
    }
}

fn change_password_failure(id: &RequestId, error: Error) -> Response {
    if let Some((status, code, message)) = change_password_failure_detail(&error) {
        return respond(id, status, code, message, Value::Null);
    }
    failure(id, error)
}

fn failure_detail(error: &Error) -> (StatusCode, u16, &'static str) {
    match error {
        Error::Credentials => (
            StatusCode::UNAUTHORIZED,
            1001,
            "用户名或密码错误，或登录已失效",
        ),
        Error::Locked => (StatusCode::LOCKED, 2006, "账号已锁定，请在 30 分钟后重试"),
        Error::InvalidTotp => (StatusCode::UNAUTHORIZED, 1001, "验证码无效或已过期"),
        Error::UsedTotp => (
            StatusCode::UNAUTHORIZED,
            1001,
            "该验证码已使用，请等待下一个验证码",
        ),
        Error::Challenge => (StatusCode::UNAUTHORIZED, 1001, "登录已失效，请重新登录"),
        Error::Rate => (
            StatusCode::TOO_MANY_REQUESTS,
            4291,
            "登录过于频繁，请稍后重试",
        ),
        Error::Permission => (StatusCode::FORBIDDEN, 1003, "没有操作权限"),
        _ => (StatusCode::SERVICE_UNAVAILABLE, 5003, "登录服务暂不可用"),
    }
}

fn failure(id: &RequestId, error: Error) -> Response {
    let (status, code, message) = failure_detail(&error);
    let mut response = respond(id, status, code, message, Value::Null);
    if status == StatusCode::TOO_MANY_REQUESTS {
        response
            .headers_mut()
            .insert(header::RETRY_AFTER, "60".parse().expect("合法重试时间"));
    }
    response
}

/// 只信任配置内的直接代理。从右向左跳过受信代理，采用最近的非受信地址。
fn client_ip(peer: SocketAddr, headers: &HeaderMap, trusted: &[IpNet]) -> IpAddr {
    let peer = peer.ip().to_canonical();
    if !is_trusted(peer, trusted) {
        return peer;
    }
    for name in ["x-forwarded-for", "x-real-ip"] {
        let Some(header) = headers.get(name).and_then(|value| value.to_str().ok()) else {
            continue;
        };
        let mut leftmost = None;
        for element in header.rsplit(',') {
            let Ok(ip) = element.trim().parse::<IpAddr>() else {
                leftmost = None;
                break;
            };
            let ip = ip.to_canonical();
            if !is_trusted(ip, trusted) {
                return ip;
            }
            leftmost = Some(ip);
        }
        if let Some(ip) = leftmost {
            return ip;
        }
    }
    peer
}

fn is_trusted(ip: IpAddr, trusted: &[IpNet]) -> bool {
    trusted.iter().any(|net| net.contains(&ip))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_trusted_proxy_addresses_affect_login_source() {
        let peer: SocketAddr = "127.0.0.1:48100".parse().unwrap();
        let trusted = ["127.0.0.0/8".parse().unwrap()];
        let mut headers = HeaderMap::new();
        headers.insert(
            "x-forwarded-for",
            "192.0.2.2, 198.51.100.9, 127.0.0.3".parse().unwrap(),
        );
        assert_eq!(client_ip(peer, &headers, &[]), peer.ip());
        assert_eq!(
            client_ip(peer, &headers, &trusted).to_string(),
            "198.51.100.9"
        );
        headers.insert("x-forwarded-for", "invalid".parse().unwrap());
        headers.insert("x-real-ip", "203.0.113.7".parse().unwrap());
        assert_eq!(
            client_ip(peer, &headers, &trusted).to_string(),
            "203.0.113.7"
        );
    }

    #[test]
    fn wrong_old_password_returns_400_instead_of_401() {
        assert_eq!(
            change_password_failure_detail(&Error::SettingsProof),
            Some((StatusCode::BAD_REQUEST, 1002, "当前密码不正确"))
        );
        assert_eq!(change_password_failure_detail(&Error::Credentials), None);
        assert_eq!(
            failure_detail(&Error::Credentials).0,
            StatusCode::UNAUTHORIZED
        );
    }
}
