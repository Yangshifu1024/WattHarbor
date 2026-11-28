//! 当前管理员的自主 MFA 登记、确认与停用。

use std::net::SocketAddr;
use std::time::Duration;

use axum::{
    Extension,
    body::Bytes,
    extract::{ConnectInfo, State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode, header},
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use redis::AsyncCommands;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use subtle::ConstantTimeEq;
use time::OffsetDateTime;
use tokio::time::{Instant, timeout, timeout_at};
use totp_rs::Secret;

use super::{
    Error, Service, authenticate, bad_request, client_ip, credentials::totp_step, failure, repo,
    sessions,
};
use crate::session;

const ENROLLMENT_SECONDS: u64 = 300;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Request {
    action: Option<String>,
    password: Option<String>,
    code: Option<String>,
    enrollment_id: Option<String>,
}

enum Action {
    Enrol(String),
    Confirm { enrollment_id: String, code: String },
    Disable { password: String, code: String },
}

impl Request {
    fn action(self) -> Option<Action> {
        let password = self.password.unwrap_or_default();
        let raw_code = self.code.unwrap_or_default();
        let code = raw_code.trim();
        let enrollment_id = self.enrollment_id.unwrap_or_default();
        let has_password = (1..=72).contains(&password.len());
        let has_code = code.len() == 6 && code.bytes().all(|byte| byte.is_ascii_digit());
        match self.action.as_deref() {
            Some("enrol") if has_password && code.is_empty() && enrollment_id.is_empty() => {
                Some(Action::Enrol(password))
            }
            Some("confirm") if password.is_empty() && has_code && enrollment_id.len() == 43 => {
                Some(Action::Confirm {
                    enrollment_id,
                    code: code.to_owned(),
                })
            }
            Some("disable") if has_password && has_code && enrollment_id.is_empty() => {
                Some(Action::Disable {
                    password,
                    code: code.to_owned(),
                })
            }
            _ => None,
        }
    }
}

#[derive(Default, Serialize)]
struct Reply {
    #[serde(skip_serializing_if = "Option::is_none")]
    enrollment_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    secret: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    otpauth_uri: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    expires_in: Option<u64>,
    mfa_enabled: bool,
    sessions_revoked: bool,
}

#[derive(Serialize, Deserialize)]
struct Pending {
    id: String,
    secret: String,
    admin_id: u64,
    auth_version: u64,
    session_id: String,
    #[serde(with = "time::serde::rfc3339")]
    expires_at: OffsetDateTime,
}

pub(super) async fn set(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let (profile, sid) = match authenticate(&service, &headers).await {
        Ok(result) => result,
        Err(error) => return failure(&id, error),
    };
    let Ok(body) = body else {
        return bad_request(&id, "请求内容无效或包含未知字段");
    };
    let mut decoder = serde_json::Deserializer::from_slice(&body);
    let Ok(request) = Request::deserialize(&mut decoder) else {
        return bad_request(&id, "请求内容无效或包含未知字段");
    };
    if decoder.end().is_err() {
        return bad_request(&id, "请求只能包含一个 JSON 对象");
    }
    let Some(action) = request.action() else {
        return bad_request(&id, "请按操作提供当前密码、绑定标识和六位验证码");
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let tracker = service.tasks.clone();
    // 受理后即使对端断开，也要等到事务和租锁释放，并在进程退出时收敛。
    let operation = tracker.spawn(async move { apply(&service, profile, sid, action, &ip).await });
    match operation.await {
        Ok(Ok(reply)) => respond(&id, StatusCode::OK, 0, "ok", reply),
        Ok(Err(error)) => settings_failure(&id, error),
        Err(_) => failure(&id, Error::SettingsUnavailable),
    }
}

async fn apply(
    service: &Service,
    profile: repo::Profile,
    sid: String,
    action: Action,
    ip: &str,
) -> Result<Reply, Error> {
    let deadline = Instant::now() + Duration::from_secs(10);
    let owner = session::random::<16>()?;
    let lock = format!("admin:mfa-settings:lock:{}", profile.id);
    let acquired = timeout_at(deadline, async {
        let attempts = sessions::count_attempt(
            &service.cache,
            &format!("admin:mfa-settings:rate:{}", profile.id),
        )
        .await?;
        if attempts > 5 {
            return Err(Error::SettingsRate);
        }
        let result: Option<String> = redis::cmd("SET")
            .arg(&lock)
            .arg(&owner)
            .arg("NX")
            .arg("EX")
            .arg(30)
            .query_async(&mut service.cache.clone())
            .await?;
        Ok(result.is_some())
    })
    .await
    .map_err(|_| Error::SettingsUnavailable)??;
    if !acquired {
        return Err(Error::SettingsBusy);
    }
    let result = timeout_at(
        deadline,
        run_in_transaction(service, &profile, &sid, action, ip),
    )
    .await
    .map_err(|_| Error::SettingsUnavailable);
    let _ = timeout(
        Duration::from_secs(1),
        sessions::compare_delete(&service.cache, &lock, &owner),
    )
    .await;
    result?
}

async fn run_in_transaction(
    service: &Service,
    profile: &repo::Profile,
    sid: &str,
    action: Action,
    ip: &str,
) -> Result<Reply, Error> {
    let mut tx = service.db.begin().await?;
    let account = repo::lock_account(&mut tx, profile.id).await?;
    if account.status != "active" || account.auth_version != profile.auth_version {
        return Err(Error::Credentials);
    }
    let key = format!("admin:mfa-settings:pending:{}", account.id);
    let reply = match action {
        Action::Enrol(password) => {
            check_password(service, &account, password).await?;
            if account.mfa_enabled {
                return Err(Error::SettingsState);
            }
            let mut bytes = [0; 20];
            getrandom::fill(&mut bytes).map_err(|_| Error::SettingsUnavailable)?;
            let secret = Secret::Raw(bytes.to_vec()).to_encoded().to_string();
            let enrollment_id = session::random::<32>()?;
            let uri = otp_uri(&account.username, &secret)?;
            let pending = Pending {
                id: enrollment_id.clone(),
                secret: secret.clone(),
                admin_id: account.id,
                auth_version: account.auth_version,
                session_id: sid.to_owned(),
                expires_at: OffsetDateTime::now_utc()
                    + time::Duration::seconds(ENROLLMENT_SECONDS as i64),
            };
            let _: () = service
                .cache
                .clone()
                .set_ex(&key, serde_json::to_string(&pending)?, ENROLLMENT_SECONDS)
                .await?;
            Reply {
                enrollment_id: Some(enrollment_id),
                secret: Some(secret),
                otpauth_uri: Some(uri),
                expires_in: Some(ENROLLMENT_SECONDS),
                ..Reply::default()
            }
        }
        Action::Confirm {
            enrollment_id,
            code,
        } => {
            if account.mfa_enabled {
                return Err(Error::SettingsState);
            }
            let raw: Option<String> = service.cache.clone().get(&key).await?;
            let raw = raw.ok_or(Error::SettingsPending)?;
            let pending: Pending =
                serde_json::from_str(&raw).map_err(|_| Error::SettingsPending)?;
            let now = OffsetDateTime::now_utc();
            if pending.admin_id != account.id
                || pending.auth_version != account.auth_version
                || pending.session_id != sid
                || now >= pending.expires_at
                || !bool::from(pending.id.as_bytes().ct_eq(enrollment_id.as_bytes()))
            {
                return Err(Error::SettingsPending);
            }
            let step = totp_step(&pending.secret, &code, now).ok_or(Error::SettingsProof)?;
            if account.mfa_secret.as_deref() == Some(pending.secret.as_str())
                && account.mfa_last_step.is_some_and(|last| step <= last)
            {
                return Err(Error::UsedTotp);
            }
            if !sessions::compare_delete(&service.cache, &key, &raw).await? {
                return Err(Error::SettingsPending);
            }
            repo::set_mfa(&mut tx, &account, Some(&pending.secret), Some(step), ip).await?;
            Reply {
                mfa_enabled: true,
                sessions_revoked: true,
                ..Reply::default()
            }
        }
        Action::Disable { password, code } => {
            check_password(service, &account, password).await?;
            let secret = account
                .mfa_secret
                .as_deref()
                .filter(|_| account.mfa_enabled)
                .ok_or(Error::SettingsState)?;
            let step =
                totp_step(secret, &code, OffsetDateTime::now_utc()).ok_or(Error::SettingsProof)?;
            if account.mfa_last_step.is_some_and(|last| step <= last) {
                return Err(Error::UsedTotp);
            }
            let _: u64 = service.cache.clone().del(&key).await?;
            repo::set_mfa(&mut tx, &account, None, None, ip).await?;
            Reply {
                sessions_revoked: true,
                ..Reply::default()
            }
        }
    };
    tx.commit().await?;
    Ok(reply)
}

async fn check_password(
    service: &Service,
    account: &repo::Account,
    password: String,
) -> Result<(), Error> {
    if service
        .passwords
        .verify(password, account.password_hash.clone())
        .await?
    {
        Ok(())
    } else {
        Err(Error::SettingsProof)
    }
}

fn otp_uri(username: &str, secret: &str) -> Result<String, Error> {
    let mut uri = reqwest::Url::parse("otpauth://totp").map_err(|_| Error::SettingsUnavailable)?;
    uri.set_path(&format!("/WattHarbor:{username}"));
    uri.query_pairs_mut()
        .append_pair("algorithm", "SHA1")
        .append_pair("digits", "6")
        .append_pair("issuer", "WattHarbor")
        .append_pair("period", "30")
        .append_pair("secret", secret);
    Ok(uri.to_string())
}

fn settings_failure(id: &RequestId, error: Error) -> Response {
    let (status, code, message) = match error {
        Error::SettingsProof | Error::InvalidTotp => {
            (StatusCode::BAD_REQUEST, 1002, "密码或验证码校验失败")
        }
        Error::UsedTotp => (
            StatusCode::BAD_REQUEST,
            1002,
            "该验证码已使用，请等待下一个验证码",
        ),
        Error::SettingsPending => (
            StatusCode::CONFLICT,
            2009,
            "绑定已过期或已被替换，请重新开始",
        ),
        Error::SettingsState => (
            StatusCode::CONFLICT,
            2009,
            "双因素认证状态已改变，请刷新后重试",
        ),
        Error::SettingsBusy => (
            StatusCode::CONFLICT,
            2009,
            "账号安全设置正在处理中，请稍后重试",
        ),
        Error::SettingsRate => (
            StatusCode::TOO_MANY_REQUESTS,
            4291,
            "安全验证过于频繁，请稍后重试",
        ),
        error => return failure(id, error),
    };
    let mut response = respond(id, status, code, message, Value::Null);
    if status == StatusCode::TOO_MANY_REQUESTS {
        response
            .headers_mut()
            .insert(header::RETRY_AFTER, "60".parse().expect("合法的重试秒数"));
    }
    response
}
