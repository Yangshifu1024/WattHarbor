//! 后台站点资料及数据范围。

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
use sqlx::{Executor, MySql, QueryBuilder, Row, mysql::MySqlRow};

use super::{
    Service, bad_request, client_ip, failure,
    repo::lock_management_profile,
    require_permission,
    resource::{path_id, resource_input},
};
use crate::{
    audit::{self, Actor, Change},
    paging,
    scope::DataScope,
};

const FIELDS: &str = "SELECT id,name,address,CAST(longitude AS CHAR) AS longitude,
 CAST(latitude AS CHAR) AS latitude,CAST(status AS CHAR) AS status,contact_phone FROM station";

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/stations", get(list).post(create))
        .route("/api/v1/admin/stations/{id}", put(update).get(detail))
}

#[derive(Serialize)]
struct Station {
    id: u64,
    name: String,
    address: Option<String>,
    longitude: f64,
    latitude: f64,
    status: String,
    contact_phone: Option<String>,
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    code: Option<String>,
    name: Option<String>,
    address: Option<String>,
    longitude: Option<f64>,
    latitude: Option<f64>,
    status: Option<String>,
    contact_phone: Option<String>,
}

impl Input {
    fn station(self, id: u64) -> Result<Station, &'static str> {
        if self.code.is_some() {
            return Err("编码已移除：站点统一使用主键 ID，请勿提交 code 字段");
        }
        let invalid = "站点参数无效：请检查名称、经纬度和状态";
        let name = self.name.unwrap_or_default();
        let longitude = self
            .longitude
            .filter(|value| (-180.0..=180.0).contains(value))
            .ok_or(invalid)?;
        let latitude = self
            .latitude
            .filter(|value| (-90.0..=90.0).contains(value))
            .ok_or(invalid)?;
        let status = self.status.unwrap_or_default();
        if name.trim().is_empty()
            || name.chars().count() > 128
            || !known_status(&status)
            || self
                .address
                .as_ref()
                .is_some_and(|value| value.chars().count() > 255)
            || self
                .contact_phone
                .as_ref()
                .is_some_and(|value| value.chars().count() > 32)
        {
            return Err(invalid);
        }
        Ok(Station {
            id,
            name: name.trim().into(),
            address: self.address,
            longitude,
            latitude,
            status,
            contact_phone: self.contact_phone,
        })
    }
}

fn known_status(status: &str) -> bool {
    matches!(status, "active" | "disabled" | "construction")
}

fn read(row: MySqlRow) -> Result<Station, sqlx::Error> {
    let coordinate = |key| {
        row.try_get::<String, _>(key)?
            .parse::<f64>()
            .map_err(|cause| sqlx::Error::Decode(Box::new(cause)))
    };
    Ok(Station {
        id: row.try_get("id")?,
        name: row.try_get("name")?,
        address: row.try_get("address")?,
        longitude: coordinate("longitude")?,
        latitude: coordinate("latitude")?,
        status: row.try_get("status")?,
        contact_phone: row.try_get("contact_phone")?,
    })
}

async fn find<'a>(
    db: impl Executor<'a, Database = MySql>,
    id: u64,
    lock: bool,
) -> Result<Station, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(FIELDS);
    query
        .push(" WHERE id=")
        .push_bind(id)
        .push(" AND deleted_at IS NULL");
    if lock {
        query.push(" FOR UPDATE");
    }
    query.build().try_map(read).fetch_one(db).await
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    let profile = match require_permission(&service, &headers, "station.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let status = paging::query(raw, "status").unwrap_or_default();
    let keyword = paging::query(raw, "keyword").unwrap_or_default();
    let keyword = keyword.trim();
    if keyword.chars().count() > 128 || (!status.is_empty() && !known_status(&status)) {
        return bad_request(&id, "关键词过长或状态无效");
    }
    let scope = match DataScope::read(&service.db, profile.id).await {
        Ok(scope) => scope,
        Err(cause) => return storage_failure(&id, cause),
    };
    let pattern = paging::like_pattern(keyword);
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*) FROM station");
    let mut rows = QueryBuilder::<MySql>::new(FIELDS);
    for query in [&mut count, &mut rows] {
        query.push(" WHERE deleted_at IS NULL");
        scope.stations(query, "id");
        if !status.is_empty() {
            query.push(" AND status=").push_bind(status.as_ref());
        }
        if !keyword.is_empty() {
            query
                .push(" AND (name LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!' OR address LIKE ")
                .push_bind(&pattern)
                .push(" ESCAPE '!')");
        }
    }
    let result = async {
        let total: i64 = count.build_query_scalar().fetch_one(&service.db).await?;
        let items = rows
            .push(" ORDER BY id DESC LIMIT ")
            .push_bind(page.size)
            .push(" OFFSET ")
            .push_bind(page.offset())
            .build()
            .try_map(read)
            .fetch_all(&service.db)
            .await?;
        Ok::<_, sqlx::Error>((items, total))
    }
    .await;
    match result {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items":items,"total":total,"page":page.number,"page_size":page.size,"permissions":profile.permissions,
            }),
        ),
        Err(cause) => storage_failure(&id, cause),
    }
}

async fn detail(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let profile = match require_permission(&service, &headers, "station.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(station) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let scope = match DataScope::read(&service.db, profile.id).await {
        Ok(scope) => scope,
        Err(cause) => return storage_failure(&id, cause),
    };
    if !scope.allows_station(station) {
        return forbidden(&id);
    }
    match find(&service.db, station, false).await {
        Ok(row) => respond(&id, StatusCode::OK, 0, "ok", row),
        Err(cause) => storage_failure(&id, cause),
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
        "station.update"
    } else {
        "station.create"
    };
    let profile = match require_permission(&service, &headers, permission).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let station = match path {
        Some(path) => match path_id(path) {
            Some(station) => station,
            None => return bad_request(&id, "ID 必须为正整数"),
        },
        None => 0,
    };
    let input: Input = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let mut row = match input.station(station) {
        Ok(row) => row,
        Err(message) => return bad_request(&id, message),
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let mut tx = match begin_read_committed(&service.db).await {
        Ok(tx) => tx,
        Err(cause) => return storage_failure(&id, cause),
    };
    let current = match lock_management_profile(&mut tx, &profile, permission).await {
        Ok(current) => current,
        Err(super::Error::Database(cause)) => return storage_failure(&id, cause),
        Err(cause) => return failure(&id, cause),
    };
    let before = if station == 0 {
        Value::Null
    } else {
        match DataScope::read(&mut *tx, current.id).await {
            Ok(scope) if scope.allows_station(station) => {}
            Ok(_) => return forbidden(&id),
            Err(cause) => return storage_failure(&id, cause),
        }
        let previous = match find(&mut *tx, station, true).await {
            Ok(row) => row,
            Err(cause) => return storage_failure(&id, cause),
        };
        match DataScope::lock(&mut tx, current.id).await {
            Ok(scope) if scope.allows_station(station) => {}
            Ok(_) => return forbidden(&id),
            Err(cause) => return storage_failure(&id, cause),
        }
        json!(previous)
    };
    let result=async{
        let action=if station==0{
            row.id=sqlx::query(
                "INSERT INTO station (name,address,longitude,latitude,status,contact_phone) VALUES (?,?,?,?,?,?)",
            ).bind(&row.name).bind(&row.address).bind(row.longitude).bind(row.latitude)
                .bind(&row.status).bind(&row.contact_phone).execute(&mut *tx).await?.last_insert_id();
            "create"
        }else{
            sqlx::query(
                "UPDATE station SET name=?,address=?,longitude=?,latitude=?,status=?,contact_phone=? WHERE id=?",
            ).bind(&row.name).bind(&row.address).bind(row.longitude).bind(row.latitude)
                .bind(&row.status).bind(&row.contact_phone).bind(station).execute(&mut *tx).await?;
            "update"
        };
        audit::append(&mut tx,&Actor{id:current.id,username:&current.username,client_ip:&ip},
            Change{module:"station",action,target_id:row.id,request_id:id.as_str(),before,after:json!(row)}
        ).await?;
        tx.commit().await
    }.await;
    match result {
        Ok(()) => respond(&id, StatusCode::OK, 0, "ok", row),
        Err(cause) => storage_failure(&id, cause),
    }
}

fn forbidden(id: &RequestId) -> Response {
    respond(
        id,
        StatusCode::FORBIDDEN,
        1003,
        "该站点不在您的数据范围内",
        Value::Null,
    )
}

fn storage_failure(id: &RequestId, cause: sqlx::Error) -> Response {
    let (status, code, message) = match cause {
        sqlx::Error::RowNotFound => (StatusCode::NOT_FOUND, 1004, "记录不存在或已删除"),
        _ => {
            tracing::warn!(%cause,"后台站点操作未完成");
            (
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
            )
        }
    };
    respond(id, status, code, message, Value::Null)
}
