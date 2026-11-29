//! 优惠券模板、发放统计和人工发券，使用中央发放请求及原有额度约束。

mod repo;

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, post, put},
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
};
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use serde_json::{Value, json, value::RawValue};
use sqlx::types::BigDecimal;
use time::OffsetDateTime;
use uuid::Uuid;

use super::{
    Service, bad_request, client_ip, failure,
    repo::lock_management_profile,
    require_permission,
    resource::{decimal_id, path_id, resource_input},
};
use crate::audit::Actor;

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Coupon {
    id: u64,
    name: String,
    discount_type: String,
    discount_value_cents: Option<i64>,
    discount_percent: Option<Percent>,
    free_minutes: Option<u32>,
    min_charge_cents: i64,
    valid_hours: u32,
    total_quota: u32,
    per_user_quota: u32,
    status: String,
    #[serde(with = "time::serde::rfc3339::option")]
    start_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    end_at: Option<OffsetDateTime>,
}

struct Percent(BigDecimal);

impl Serialize for Percent {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(&self.0.normalized().to_plain_string())
    }
}

impl<'de> Deserialize<'de> for Percent {
    fn deserialize<D: Deserializer<'de>>(decoder: D) -> Result<Self, D::Error> {
        let wire = Box::<RawValue>::deserialize(decoder)?;
        let text;
        let raw = if wire.get().starts_with('"') {
            text = serde_json::from_str::<String>(wire.get()).map_err(serde::de::Error::custom)?;
            text.as_str()
        } else {
            wire.get()
        };
        if !raw
            .bytes()
            .all(|byte| byte.is_ascii_digit() || matches!(byte, b'+' | b'-' | b'.' | b'e' | b'E'))
        {
            return Err(serde::de::Error::custom("折扣须为十进制数"));
        }
        raw.parse().map(Self).map_err(serde::de::Error::custom)
    }
}

impl Coupon {
    fn validate(&self) -> Result<(), &'static str> {
        if self.id != 0
            || !valid_name(&self.name)
            || self.min_charge_cents < 0
            || !(1..=87_600).contains(&self.valid_hours)
            || self.per_user_quota == 0
            || self
                .start_at
                .zip(self.end_at)
                .is_some_and(|(start, end)| end <= start)
        {
            return Err("优惠券名称、有效期或额度无效");
        }
        let valid = match (
            &*self.discount_type,
            self.discount_value_cents,
            &self.discount_percent,
            self.free_minutes,
        ) {
            ("amount", Some(value), None, None) => value > 0,
            ("percentage", None, Some(Percent(rate)), None) => {
                (-1..=2).contains(&rate.normalized().fractional_digit_count())
                    && rate > &BigDecimal::from(0_u8)
                    && rate < &BigDecimal::from(100_u8)
            }
            ("time_free", None, None, Some(minutes)) => (1..=1440).contains(&minutes),
            _ => false,
        };
        if !valid {
            return Err(
                "优惠参数无效：满减分值须大于 0，折扣为 0–100 之间，免费时长为 1–1440 分钟",
            );
        }
        Ok(())
    }
}

fn valid_name(name: &str) -> bool {
    !name.trim().is_empty() && name.chars().count() <= 128
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Update {
    name: String,
    status: String,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Grant {
    request_id: String,
    #[serde(deserialize_with = "decimal_id")]
    user_id: u64,
}

#[derive(Serialize)]
struct GrantReply {
    coupon_grant_id: u64,
    request_id: String,
}

pub(super) enum Error {
    Input(&'static str),
    Conflict,
    Auth(super::Error),
    Storage(sqlx::Error),
}

impl From<sqlx::Error> for Error {
    fn from(cause: sqlx::Error) -> Self {
        if matches!(&cause, sqlx::Error::Database(error) if error.is_unique_violation()) {
            Self::Conflict
        } else {
            Self::Storage(cause)
        }
    }
}

impl From<super::Error> for Error {
    fn from(cause: super::Error) -> Self {
        match cause {
            super::Error::Database(cause) => Self::Storage(cause),
            cause => Self::Auth(cause),
        }
    }
}

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/coupons", get(list).post(create))
        .route("/api/v1/admin/coupons/{id}", put(update))
        .route("/api/v1/admin/coupons/{id}/stats", get(stats))
        .route("/api/v1/admin/coupons/{id}/grants", post(grant))
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "coupon.read").await {
        return failure(&id, cause);
    }
    response(
        &id,
        repo::list(&service.db)
            .await
            .map(|items| json!({"items":items}))
            .map_err(Error::from),
    )
}

async fn stats(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "coupon.read").await {
        return failure(&id, cause);
    }
    let Some(target) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    response(
        &id,
        repo::stats(&service.db, target).await.map_err(Error::from),
    )
}

async fn create(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    const PERMISSION: &str = "coupon.create";
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let mut coupon: Coupon = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    if let Err(message) = coupon.validate() {
        return bad_request(&id, message);
    }
    coupon.status = "active".into();
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let result = async {
        let mut tx = begin_read_committed(&service.db).await?;
        let current = lock_management_profile(&mut tx, &profile, PERMISSION).await?;
        let actor = Actor {
            id: current.id,
            username: &current.username,
            client_ip: &ip,
        };
        repo::create(&mut tx, &actor, id.as_str(), &mut coupon).await?;
        tx.commit().await?;
        Ok(coupon)
    }
    .await;
    response(&id, result)
}

async fn update(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    const PERMISSION: &str = "coupon.update";
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(target) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let input: Update = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    if !valid_name(&input.name) || !matches!(input.status.as_str(), "active" | "disabled") {
        return bad_request(&id, "名称或状态无效");
    }
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let result = async {
        let mut tx = begin_read_committed(&service.db).await?;
        let current = lock_management_profile(&mut tx, &profile, PERMISSION).await?;
        let actor = Actor {
            id: current.id,
            username: &current.username,
            client_ip: &ip,
        };
        repo::update(&mut tx, &actor, id.as_str(), target, &input).await?;
        tx.commit().await?;
        Ok(input)
    }
    .await;
    response(&id, result)
}

async fn grant(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    const PERMISSION: &str = "coupon.grant";
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(target) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let grant: Grant = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    if grant.user_id == 0
        || grant.request_id.len() != 36
        || Uuid::parse_str(&grant.request_id).is_err()
    {
        return bad_request(&id, "请求编号或用户编号无效");
    }
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let result = async {
        let mut tx = begin_read_committed(&service.db).await?;
        let current = lock_management_profile(&mut tx, &profile, PERMISSION).await?;
        let actor = Actor {
            id: current.id,
            username: &current.username,
            client_ip: &ip,
        };
        let coupon_grant_id = repo::grant(&mut tx, &actor, target, &grant).await?;
        tx.commit().await?;
        Ok(GrantReply {
            coupon_grant_id,
            request_id: grant.request_id,
        })
    }
    .await;
    response(&id, result)
}

pub(super) fn response<T: Serialize>(id: &RequestId, result: Result<T, Error>) -> Response {
    let (status, code, message) = match result {
        Ok(value) => return respond(id, StatusCode::OK, 0, "ok", value),
        Err(Error::Input(message)) => return bad_request(id, message),
        Err(Error::Conflict) => (
            StatusCode::CONFLICT,
            2009,
            "当前记录状态不允许此操作，请刷新后重试",
        ),
        Err(Error::Auth(cause)) => return failure(id, cause),
        Err(Error::Storage(sqlx::Error::RowNotFound)) => {
            (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除")
        }
        Err(Error::Storage(cause)) => {
            tracing::warn!(%cause, "后台优惠券操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
