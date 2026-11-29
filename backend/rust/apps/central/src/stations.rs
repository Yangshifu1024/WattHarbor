//! 公开站点定位、详情与设备运行信息。

mod runtime;

use std::collections::HashMap;

use axum::{
    Extension, Router,
    extract::{Path, RawQuery, State, rejection::PathRejection},
    http::StatusCode,
    response::Response,
    routing::get,
};
use backend_infra::{
    http::{RequestId, bad_request, respond},
    service_client::Client,
};
use serde::Serialize;
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow};

use self::runtime::{Counts, Runtime};
use crate::{announcements, paging};

const FIELDS: &str = "id, name, address, CAST(longitude AS CHAR) AS longitude,
    CAST(latitude AS CHAR) AS latitude, CAST(status AS CHAR) AS status, contact_phone";

#[derive(Clone)]
struct Service {
    db: MySqlPool,
    gateway: Option<Client>,
}

#[derive(Serialize)]
struct Station {
    id: u64,
    id_text: String,
    name: String,
    address: Option<String>,
    longitude: String,
    latitude: String,
    status: String,
    contact_phone: Option<String>,
}

#[derive(Serialize)]
struct Nearby {
    #[serde(flatten)]
    station: Station,
    #[serde(flatten)]
    ports: Counts,
    distance_km: Option<f64>,
}

#[derive(Serialize)]
struct Detail {
    #[serde(flatten)]
    station: Station,
    announcements: Vec<announcements::Public>,
    devices: Vec<Runtime>,
}

pub(crate) fn router(db: MySqlPool, gateway: Option<Client>) -> Router {
    Router::new()
        .route("/api/v1/user/station/nearby", get(nearby))
        .route("/api/v1/user/station/{id}", get(detail))
        .with_state(Service { db, gateway })
}

async fn nearby(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    RawQuery(raw): RawQuery,
) -> Response {
    let raw = raw.as_deref().unwrap_or_default();
    let coordinates = match coordinates(raw) {
        Ok(value) => value,
        Err(message) => return bad_request(&id, message, &[]),
    };
    let fallback = if coordinates.is_some() { 20 } else { 10 };
    let page = match paging::read(raw, fallback) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message, &[]),
    };
    let radius = paging::query(raw, "radius_km").filter(|value| !value.is_empty());
    let radius = match radius.as_deref().map(str::parse::<f64>).transpose() {
        Ok(radius) if (1.0..=50.0).contains(&radius.unwrap_or(50.0)) => radius.unwrap_or(50.0),
        _ => return bad_request(&id, "搜索半径须为1至50公里", &[]),
    };
    match service.list(&page, coordinates, radius).await {
        Ok(items) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items":items, "page":page.number, "page_size":page.size, "located":coordinates.is_some()}),
        ),
        Err(cause) => unavailable(&id, cause, "站点暂时无法读取"),
    }
}

async fn detail(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let number = path.ok().map(|Path(value)| value);
    let Some(station_id) = number
        .as_deref()
        .map(str::trim)
        .filter(|value| value.bytes().all(|byte| byte.is_ascii_digit()))
        .and_then(|value| value.parse::<u64>().ok())
        .filter(|id| *id != 0)
    else {
        return bad_request(&id, "站点 ID 无效", &[]);
    };
    let mut query = QueryBuilder::<MySql>::new("SELECT ");
    query
        .push(FIELDS)
        .push(" FROM station WHERE deleted_at IS NULL AND status = 'active' AND id = ")
        .push_bind(station_id);
    let station = match query
        .build()
        .try_map(read_station)
        .fetch_one(&service.db)
        .await
    {
        Ok(station) => station,
        Err(sqlx::Error::RowNotFound) => {
            return respond(&id, StatusCode::NOT_FOUND, 1004, "站点不存在", Value::Null);
        }
        Err(cause) => return unavailable(&id, cause, "站点暂时无法读取"),
    };
    let announcements = match announcements::active(&service.db, 50, 0, Some(station_id)).await {
        Ok(items) => items,
        Err(cause) => return unavailable(&id, cause, "站点公告暂时无法读取"),
    };
    let rows = match runtime::devices(&service.db, &[station_id]).await {
        Ok(rows) => rows,
        Err(cause) => return unavailable(&id, cause, "站点设备暂时无法读取"),
    };
    let devices = runtime::views(service.gateway.as_ref(), &rows).await;
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        Detail {
            station,
            announcements,
            devices,
        },
    )
}

impl Service {
    async fn list(
        &self,
        page: &paging::Page,
        coordinates: Option<(f64, f64)>,
        radius: f64,
    ) -> Result<Vec<Nearby>, sqlx::Error> {
        let mut query = QueryBuilder::<MySql>::new("SELECT ");
        if let Some((longitude, latitude)) = coordinates {
            query
                .push("* FROM (SELECT ")
                .push(FIELDS)
                .push(", ROUND(6371 * ACOS(LEAST(1, COS(RADIANS(")
                .push_bind(latitude)
                .push(")) * COS(RADIANS(latitude)) * COS(RADIANS(longitude) - RADIANS(")
                .push_bind(longitude)
                .push(")) + SIN(RADIANS(")
                .push_bind(latitude)
                .push(
                    ")) * SIN(RADIANS(latitude)))), 3) AS distance_km
                       FROM station WHERE deleted_at IS NULL AND status = 'active') nearby
                       WHERE distance_km <= ",
                )
                .push_bind(radius)
                .push(" ORDER BY distance_km ASC, id ASC");
        } else {
            query.push(FIELDS).push(
                ", NULL AS distance_km FROM station
                WHERE deleted_at IS NULL AND status = 'active' ORDER BY created_at DESC, id DESC",
            );
        }
        query
            .push(" LIMIT ")
            .push_bind(page.size)
            .push(" OFFSET ")
            .push_bind(page.offset());
        let mut stations = query
            .build()
            .try_map(|row: MySqlRow| {
                let distance = row.try_get("distance_km")?;
                Ok(Nearby {
                    distance_km: distance,
                    station: read_station(row)?,
                    ports: Counts::zero(),
                })
            })
            .fetch_all(&self.db)
            .await?;
        let indices: HashMap<_, _> = stations
            .iter()
            .enumerate()
            .map(|(ix, item)| (item.station.id, ix))
            .collect();
        let ids: Vec<_> = stations.iter().map(|item| item.station.id).collect();
        let rows = runtime::devices(&self.db, &ids).await?;
        let views = runtime::views(self.gateway.as_ref(), &rows).await;
        for (row, view) in rows.iter().zip(views) {
            if let Some(&index) = indices.get(&row.station) {
                stations[index].ports.add(view.ports);
            }
        }
        Ok(stations)
    }
}

fn coordinates(raw: &str) -> Result<Option<(f64, f64)>, &'static str> {
    let longitude = paging::query(raw, "longitude").filter(|value| !value.is_empty());
    let latitude = paging::query(raw, "latitude").filter(|value| !value.is_empty());
    let (longitude, latitude) = match (longitude, latitude) {
        (None, None) => return Ok(None),
        (Some(longitude), Some(latitude)) => (longitude, latitude),
        _ => return Err("经纬度需同时提供"),
    };
    let longitude: f64 = longitude.parse().map_err(|_| "经纬度格式无效")?;
    let latitude: f64 = latitude.parse().map_err(|_| "经纬度格式无效")?;
    if !(-180.0..=180.0).contains(&longitude) || !(-90.0..=90.0).contains(&latitude) {
        return Err("经纬度超出有效范围");
    }
    Ok(Some((longitude, latitude)))
}

fn read_station(row: MySqlRow) -> Result<Station, sqlx::Error> {
    let id = row.try_get::<u64, _>("id")?;
    Ok(Station {
        id,
        id_text: id.to_string(),
        name: row.try_get("name")?,
        address: row.try_get("address")?,
        longitude: row.try_get("longitude")?,
        latitude: row.try_get("latitude")?,
        status: row.try_get("status")?,
        contact_phone: row.try_get("contact_phone")?,
    })
}

fn unavailable(id: &RequestId, cause: sqlx::Error, message: &str) -> Response {
    tracing::warn!(%cause, "公开站点查询未完成");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        message,
        Value::Null,
    )
}
