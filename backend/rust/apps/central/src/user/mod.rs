//! 用户登录、刷新、注销与档案服务。

mod jwt;
mod nickname;
mod repo;
mod session;

pub use jwt::Jwt;

use std::{sync::Arc, time::Duration};

use anyhow::{Context, Result, ensure};
use axum::{
    Extension, Router,
    body::Bytes,
    extract::{DefaultBodyLimit, State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, post},
};
use backend_infra::http::{RequestId, respond};
use clap::ValueEnum;
use jwt::ACCESS_SECONDS;
use redis::aio::ConnectionManager;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::MySqlPool;

#[derive(Clone, Copy, ValueEnum)]
pub enum LoginMode {
    Wechat,
    Development,
}

/// 凭据只为微信 code 交换使用，永不写入日志。
pub enum Login {
    Wechat {
        client: reqwest::Client,
        app_id: String,
        secret: String,
    },
    Development,
}

#[derive(Deserialize)]
struct Identity {
    #[serde(default)]
    openid: String,
    unionid: Option<String>,
    #[serde(default)]
    errcode: i64,
}

impl Login {
    pub fn new(mode: LoginMode, appid: Option<String>, secret: Option<String>) -> Result<Self> {
        match mode {
            LoginMode::Development => Ok(Self::Development),
            LoginMode::Wechat => Ok(Self::Wechat {
                client: reqwest::Client::builder()
                    .connect_timeout(Duration::from_secs(3))
                    .timeout(Duration::from_secs(5))
                    .redirect(reqwest::redirect::Policy::none())
                    .retry(reqwest::retry::never())
                    .build()
                    .context("装配微信登录客户端")?,
                app_id: appid
                    .filter(|value| !value.is_empty())
                    .context("缺少 WECHAT_APPID")?,
                secret: secret
                    .filter(|value| !value.is_empty())
                    .context("缺少 WECHAT_SECRET")?,
            }),
        }
    }

    /// 只向微信的固定 HTTPS 入口交换一次用后即失效的 code。
    async fn exchange(&self, code: &str) -> Result<Identity> {
        match self {
            Self::Development => {
                let account = code
                    .strip_prefix("dev:")
                    .filter(|account| {
                        (1..=64).contains(&account.len())
                            && account.bytes().all(|byte| {
                                byte.is_ascii_alphanumeric() || matches!(byte, b'-' | b'_')
                            })
                    })
                    .context("开发登录编号无效")?;
                Ok(Identity {
                    openid: format!("development:{account}"),
                    unionid: None,
                    errcode: 0,
                })
            }
            Self::Wechat {
                client,
                app_id,
                secret,
            } => {
                let result: Identity = client
                    .get("https://api.weixin.qq.com/sns/jscode2session")
                    .query(&[
                        ("appid", app_id.as_str()),
                        ("secret", secret.as_str()),
                        ("js_code", code),
                        ("grant_type", "authorization_code"),
                    ])
                    .send()
                    .await?
                    .error_for_status()?
                    .json()
                    .await?;
                ensure!(
                    result.errcode == 0 && !result.openid.is_empty(),
                    "微信未返回用户身份"
                );
                Ok(result)
            }
        }
    }
}

#[derive(Clone)]
struct Service {
    db: MySqlPool,
    cache: ConnectionManager,
    jwt: Arc<Jwt>,
    login: Arc<Login>,
}

pub fn router(db: MySqlPool, cache: ConnectionManager, jwt: Jwt, login: Login) -> Router {
    Router::new()
        .route(
            "/api/v1/user/auth/login",
            post(login_user).layer(DefaultBodyLimit::max(16 << 10)),
        )
        .route("/api/v1/user/auth/refresh", post(refresh))
        .route("/api/v1/user/auth/logout", post(logout))
        .route("/api/v1/user/profile", get(profile))
        .route(
            "/api/v1/user/profile/nickname",
            post(nickname::set).layer(DefaultBodyLimit::max(4 << 10)),
        )
        .with_state(Service {
            db,
            cache,
            jwt: Arc::new(jwt),
            login: Arc::new(login),
        })
}

#[derive(Serialize)]
struct SessionReply {
    jwt: String,
    token: String,
    refresh_token: String,
    jwt_expires_in: i64,
}

impl SessionReply {
    /// 旧客户端同时读取 jwt 和 token，两者指向同一签名。
    fn new(access: String, refresh: String) -> Self {
        Self {
            token: access.clone(),
            jwt: access,
            refresh_token: refresh,
            jwt_expires_in: ACCESS_SECONDS,
        }
    }
}

#[derive(Serialize)]
struct LoginReply {
    #[serde(flatten)]
    session: SessionReply,
    user_id: String,
    is_new_user: bool,
}

async fn login_user(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    input: Result<Bytes, BytesRejection>,
) -> Response {
    #[derive(Deserialize)]
    struct Request {
        code: String,
    }
    let request = input
        .ok()
        .and_then(|bytes| serde_json::from_slice::<Request>(&bytes).ok())
        .filter(|request| (1..=128).contains(&request.code.chars().count()));
    let Some(request) = request else {
        return error(&id, StatusCode::BAD_REQUEST, 1005, "invalid login code");
    };
    let Ok(identity) = service.login.exchange(&request.code).await else {
        // reqwest 错误可能包含请求 URL 里的凭据，只向调用方返回固定错误。
        return error(&id, StatusCode::BAD_GATEWAY, 3001, "WeChat login failed");
    };
    let account = match repo::login(
        &service.db,
        &identity.openid,
        identity
            .unionid
            .as_deref()
            .filter(|value| !value.is_empty()),
    )
    .await
    {
        Ok(account) => account,
        Err(repo::Error::Frozen) => return frozen(&id),
        Err(_) => {
            return error(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "login storage unavailable",
            );
        }
    };
    let Ok((sid, refresh)) = session::create(&service.cache, account.id, &identity.openid).await
    else {
        return error(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "session storage unavailable",
        );
    };
    let Some(session) = signed_session(&service, account.id, &identity.openid, &sid, refresh).await
    else {
        return error(
            &id,
            StatusCode::INTERNAL_SERVER_ERROR,
            5001,
            "token signing failed",
        );
    };
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        LoginReply {
            session,
            user_id: account.id.to_string(),
            is_new_user: account.is_new,
        },
    )
}

async fn refresh(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let rotated = match session::rotate(&service.cache, bearer(&headers)).await {
        Ok(record) => record,
        Err(session::Error::Invalid) => return invalid_refresh(&id),
        Err(_) => {
            return error(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "session storage unavailable",
            );
        }
    };
    match repo::active(&service.db, rotated.user_id).await {
        Ok(true) => {}
        Ok(false) => {
            let _ = session::revoke(&service.cache, &rotated.refresh).await;
            return frozen(&id);
        }
        Err(_) => {
            return error(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "user status unavailable",
            );
        }
    }
    match signed_session(
        &service,
        rotated.user_id,
        &rotated.openid,
        &rotated.sid,
        rotated.refresh,
    )
    .await
    {
        Some(session) => respond(&id, StatusCode::OK, 0, "ok", session),
        None => error(
            &id,
            StatusCode::INTERNAL_SERVER_ERROR,
            5001,
            "token signing failed",
        ),
    }
}

/// 签发失败时撤销刚创建或轮换的会话。
async fn signed_session(
    service: &Service,
    id: u64,
    openid: &str,
    sid: &str,
    refresh: String,
) -> Option<SessionReply> {
    match service.jwt.sign(id, openid, sid) {
        Ok(access) => Some(SessionReply::new(access, refresh)),
        Err(_) => {
            let _ = session::revoke(&service.cache, &refresh).await;
            None
        }
    }
}

async fn logout(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    match session::revoke(&service.cache, bearer(&headers)).await {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", json!({"logged_out":true})),
        Err(session::Error::Invalid) => invalid_refresh(&id),
        Err(_) => error(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "session storage unavailable",
        ),
    }
}

async fn profile(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let user = match authenticate(&service, bearer(&headers)).await {
        Ok(user) => user,
        Err(failure) => return failure.profile_response(&id),
    };
    match repo::profile(&service.db, user).await {
        Ok(profile) => respond(&id, StatusCode::OK, 0, "ok", profile),
        Err(_) => error(
            &id,
            StatusCode::SERVICE_UNAVAILABLE,
            5001,
            "profile storage unavailable",
        ),
    }
}

enum AuthError {
    InvalidToken,
    Expired,
    SessionUnavailable,
    Frozen,
    UserUnavailable,
}

impl AuthError {
    fn authenticated_response(self, id: &RequestId) -> Response {
        match self {
            Self::InvalidToken | Self::Expired => {
                error(id, StatusCode::UNAUTHORIZED, 1001, "登录已失效，请重新登录")
            }
            Self::Frozen => error(id, StatusCode::FORBIDDEN, 1003, "账号已冻结"),
            Self::SessionUnavailable | Self::UserUnavailable => error(
                id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "认证服务暂时不可用，请稍后重试",
            ),
        }
    }

    fn profile_response(self, id: &RequestId) -> Response {
        match self {
            Self::InvalidToken => error(id, StatusCode::UNAUTHORIZED, 1001, "access token invalid"),
            Self::Expired => error(id, StatusCode::UNAUTHORIZED, 1001, "session expired"),
            Self::SessionUnavailable => error(
                id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "session storage unavailable",
            ),
            Self::Frozen => frozen(id),
            Self::UserUnavailable => error(
                id,
                StatusCode::SERVICE_UNAVAILABLE,
                5001,
                "user status unavailable",
            ),
        }
    }
}

/// 每次请求验证令牌、当前 Redis 会话和用户状态。
async fn authenticate(service: &Service, token: &str) -> Result<u64, AuthError> {
    let (user, sid) = service.jwt.verify(token).ok_or(AuthError::InvalidToken)?;
    match session::exists(&service.cache, &sid).await {
        Ok(true) => {}
        Ok(false) => return Err(AuthError::Expired),
        Err(_) => return Err(AuthError::SessionUnavailable),
    }
    match repo::active(&service.db, user).await {
        Ok(true) => Ok(user),
        Ok(false) => Err(AuthError::Frozen),
        Err(_) => Err(AuthError::UserUnavailable),
    }
}

fn bearer(headers: &HeaderMap) -> &str {
    let mut words = headers
        .get("authorization")
        .and_then(|value| value.to_str().ok())
        .unwrap_or_default()
        .split_whitespace();
    match (words.next(), words.next(), words.next()) {
        (Some(kind), Some(token), None) if kind.eq_ignore_ascii_case("bearer") => token,
        _ => "",
    }
}

fn invalid_refresh(id: &RequestId) -> Response {
    error(id, StatusCode::UNAUTHORIZED, 1001, "refresh token invalid")
}

fn frozen(id: &RequestId) -> Response {
    error(id, StatusCode::FORBIDDEN, 1003, "account frozen")
}

fn error(id: &RequestId, status: StatusCode, code: u16, message: &str) -> Response {
    respond(id, status, code, message, Value::Null)
}
