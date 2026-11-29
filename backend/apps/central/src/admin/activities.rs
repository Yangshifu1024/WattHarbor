//! 后台活动配置保存原有触发类型、适用时间和奖励券绑定。

mod repo;

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, RawQuery, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, put},
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use time::{Duration, OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};

use super::{
    Service, bad_request, client_ip,
    coupons::{Error, response},
    failure,
    repo::lock_management_profile,
    require_permission,
    resource::{path_id, resource_input},
};
use crate::{audit::Actor, paging};

const PERMISSION: &str = "coupon.activity.manage";
const INVALID: &str = "活动规则无效：名称不能为空，门槛为非负分，窗口须为 RFC3339 且结束晚于开始，满减须设门槛，邀请有奖须设邀请人券";

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    name: String,
    trigger_type: String,
    coupon_id: u64,
    inviter_coupon_id: Option<u64>,
    threshold_cents: i64,
    max_grants: i64,
    per_user_limit: i64,
    status: String,
    start_at: String,
    end_at: String,
}

struct Activity {
    input: Input,
    start: OffsetDateTime,
    end: OffsetDateTime,
}

impl Input {
    fn activity(mut self, now: OffsetDateTime) -> Option<Activity> {
        if self.status.is_empty() {
            self.status = "active".into();
        }
        let parse = |value| {
            OffsetDateTime::parse(value, &Rfc3339)
                .ok()?
                .checked_to_offset(UtcOffset::UTC)
        };
        let start = parse(&self.start_at)?;
        let end = parse(&self.end_at)?;
        if self.name.is_empty()
            || self.name.chars().count() > 128
            || self.coupon_id == 0
            || !valid_status(&self.status)
            || start >= end
            || end > now + Duration::days(365)
            || self.threshold_cents < 0
            || self.max_grants < 0
            || self.per_user_limit < 0
        {
            return None;
        }
        let valid = match self.trigger_type.as_str() {
            "threshold_redeem" => self.threshold_cents > 0,
            "invite_reward" => self.inviter_coupon_id.is_some_and(|id| id > 0),
            "first_recharge" | "holiday" => self.threshold_cents == 0,
            _ => false,
        };
        valid.then_some(Activity {
            input: self,
            start,
            end,
        })
    }
}

fn valid_status(status: &str) -> bool {
    matches!(status, "active" | "disabled")
}

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/coupon-activities", get(list).post(create))
        .route("/api/v1/admin/coupon-activities/{id}", put(update))
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "coupon.activity.read").await {
        return failure(&id, cause);
    }
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let status = paging::query(raw, "status").unwrap_or_default();
    let keyword = paging::query(raw, "keyword").unwrap_or_default();
    let keyword = keyword.trim();
    if keyword.chars().count() > 128 || (!status.is_empty() && !valid_status(&status)) {
        return bad_request(&id, "关键词过长或状态无效");
    }
    if page.number > 100_000 {
        return bad_request(&id, "分页或活动状态无效");
    }
    let result = repo::list(&service.db, &page, &status, keyword).await
        .map(|(items,total)| json!({"items":items,"total":total,"page":page.number,"page_size":page.size}))
        .map_err(Error::from);
    response(&id, result)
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
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let target = if let Some(path) = path {
        let Some(target) = path_id(path) else {
            return bad_request(&id, "ID 必须为正整数");
        };
        Some(target)
    } else {
        None
    };
    let input: Input = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let Some(activity) = input.activity(OffsetDateTime::now_utc()) else {
        return bad_request(
            &id,
            if target.is_some() {
                "活动规则无效"
            } else {
                INVALID
            },
        );
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let result = async {
        let mut tx = begin_read_committed(&service.db).await?;
        let current = lock_management_profile(&mut tx, &profile, PERMISSION).await?;
        let actor = Actor {
            id: current.id,
            username: &current.username,
            client_ip: &ip,
        };
        let target = repo::save(&mut tx, &actor, id.as_str(), target, activity).await?;
        tx.commit().await?;
        Ok(json!({"id":target}))
    }
    .await;
    match result {
        Err(Error::Storage(sqlx::Error::RowNotFound)) if target.is_some() => respond(
            &id,
            StatusCode::NOT_FOUND,
            1004,
            "活动规则不存在",
            Value::Null,
        ),
        result => response(&id, result),
    }
}
