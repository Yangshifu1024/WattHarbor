//! 经营看板按北京时间归集全局业务数据和已经保存的结算金额。

use std::collections::BTreeMap;

use axum::{
    Extension,
    extract::State,
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use serde::Serialize;
use serde_json::Value;
use sqlx::{MySqlPool, Row, mysql::MySqlRow};
use time::{Duration, OffsetDateTime, UtcOffset};

use super::{Service, failure, require_permission};

const BEIJING: UtcOffset = match UtcOffset::from_hms(8, 0, 0) {
    Ok(offset) => offset,
    Err(_) => panic!("东八区偏移有效"),
};

#[derive(Serialize)]
struct Metrics {
    charging_orders: i64,
    today_orders: i64,
    total_users: i64,
    new_users: i64,
    today_charging_users: i64,
    station_count: i64,
    device_count: i64,
    today_order_users: i64,
    today_completed_orders: i64,
    today_settled_cents: i64,
    active_alerts: i64,
    daily_trend: Vec<Day>,
    #[serde(with = "time::serde::rfc3339")]
    updated_at: OffsetDateTime,
}

#[derive(Serialize)]
struct Day {
    day: String,
    completed_orders: i64,
    settled_cents: i64,
}

pub(super) async fn read(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "dashboard.read").await {
        return failure(&id, cause);
    }
    match metrics(&service.db, OffsetDateTime::now_utc()).await {
        Ok(result) => respond(&id, StatusCode::OK, 0, "ok", result),
        Err(cause) => {
            tracing::warn!(%cause, "经营看板数据暂不可读");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "仪表盘数据暂不可用",
                Value::Null,
            )
        }
    }
}

async fn metrics(db: &MySqlPool, now: OffsetDateTime) -> anyhow::Result<Metrics> {
    let today = now.to_offset(BEIJING).date();
    let local_midnight = today.midnight().assume_offset(BEIJING);
    let start = local_midnight.to_offset(UtcOffset::UTC);
    let end = start + Duration::days(1);
    let first = start - Duration::days(6);

    let totals = counts(db, start, end);
    let trend = sqlx::query_as::<_, (String, i64, String)>(
        "SELECT DATE_FORMAT(DATE_ADD(ended_at, INTERVAL 8 HOUR), '%Y-%m-%d') AS day,
         COUNT(*), CAST(SUM(total_cents) AS CHAR) FROM charge_order
         WHERE deleted_at IS NULL AND ended_at>=? AND ended_at<? AND total_cents IS NOT NULL
         GROUP BY day",
    )
    .bind(first)
    .bind(end)
    .fetch_all(db);
    let (row, trend) = tokio::try_join!(totals, trend)?;
    let mut saved = BTreeMap::new();
    for (day, completed, cents) in trend {
        saved.insert(day, (completed, cents.parse::<i64>()?));
    }
    let daily_trend = (0..=6)
        .rev()
        .map(|offset| {
            let day = (today - Duration::days(offset)).to_string();
            let (completed_orders, settled_cents) = saved.remove(&day).unwrap_or_default();
            Day {
                day,
                completed_orders,
                settled_cents,
            }
        })
        .collect::<Vec<_>>();
    let today = daily_trend.last().expect("看板包含今日及之前六天");
    Ok(Metrics {
        charging_orders: row.try_get("charging_orders")?,
        today_orders: row.try_get("today_orders")?,
        total_users: row.try_get("total_users")?,
        new_users: row.try_get("new_users")?,
        today_charging_users: row.try_get("today_charging_users")?,
        station_count: row.try_get("station_count")?,
        device_count: row.try_get("device_count")?,
        today_order_users: row.try_get("today_order_users")?,
        today_completed_orders: today.completed_orders,
        today_settled_cents: today.settled_cents,
        active_alerts: row.try_get("active_alerts")?,
        daily_trend,
        updated_at: now,
    })
}

async fn counts(
    db: &MySqlPool,
    start: OffsetDateTime,
    end: OffsetDateTime,
) -> Result<MySqlRow, sqlx::Error> {
    sqlx::query(
        "SELECT
         (SELECT COUNT(*) FROM charge_order WHERE deleted_at IS NULL AND business_status='charging') AS charging_orders,
         (SELECT COUNT(*) FROM charge_order WHERE deleted_at IS NULL AND created_at>=? AND created_at<?) AS today_orders,
         (SELECT COUNT(DISTINCT user_id) FROM charge_order
            WHERE deleted_at IS NULL AND created_at>=? AND created_at<?) AS today_order_users,
         (SELECT COUNT(DISTINCT user_id) FROM charge_order
            WHERE deleted_at IS NULL AND started_at>=? AND started_at<?) AS today_charging_users,
         (SELECT COUNT(*) FROM user WHERE deleted_at IS NULL) AS total_users,
         (SELECT COUNT(*) FROM user WHERE deleted_at IS NULL AND created_at>=? AND created_at<?) AS new_users,
         (SELECT COUNT(*) FROM station WHERE deleted_at IS NULL) AS station_count,
         (SELECT COUNT(*) FROM device_meta WHERE deleted_at IS NULL) AS device_count,
         (SELECT COUNT(*) FROM alert_event WHERE status IN ('active','acknowledged')) AS active_alerts",
    )
    .bind(start).bind(end)
    .bind(start).bind(end)
    .bind(start).bind(end)
    .bind(start).bind(end)
    .fetch_one(db).await
}
