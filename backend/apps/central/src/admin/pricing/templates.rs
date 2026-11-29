//! 计费模板维护。停用与删除不追溯已发布规则或冻结计价。

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    body::Bytes,
    extract::{
        ConnectInfo, Path, State,
        rejection::{BytesRejection, PathRejection},
    },
    http::{HeaderMap, Method, StatusCode},
    response::Response,
    routing::{get, post, put},
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, Row, Transaction, types::Json};

use super::{Error, error_response};
use crate::{
    admin::{
        Service, bad_request, client_ip, failure,
        repo::lock_management_profile,
        require_permission,
        resource::{path_id, resource_input},
    },
    audit::{self, Actor, Change},
    charging::pricing::{RuleSpec, Scheme, first_package_spec},
};

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route(
            "/api/v1/admin/settings/charging-schemes",
            get(list).post(create),
        )
        .route(
            "/api/v1/admin/settings/charging-schemes/{id}",
            put(update).delete(change),
        )
        .route(
            "/api/v1/admin/settings/charging-schemes/{id}/status",
            post(change),
        )
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    scheme: super::SchemeInput,
    expected_version: u32,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct ChangeInput {
    expected_version: u32,
    status: String,
}

#[derive(Serialize)]
struct Template {
    id: u64,
    version: u32,
    status: String,
    scheme: Value,
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let profile = match require_permission(&service, &headers, "pricing.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let rows = sqlx::query_as::<_, (u64, u32, String, Json<Value>)>(
        "SELECT id,version,CAST(status AS CHAR),spec_json FROM pricing_template
         WHERE deleted_at IS NULL ORDER BY id DESC",
    )
    .fetch_all(&service.db)
    .await;
    let rows = match rows {
        Ok(rows) => rows,
        Err(cause) => return error_response(&id, cause.into()),
    };
    let items: Vec<_> = rows
        .into_iter()
        .filter_map(|(id, version, status, Json(spec))| {
            let scheme = super::scheme_view(spec)?;
            Some(Template {
                id,
                version,
                status,
                scheme,
            })
        })
        .collect();
    respond(
        &id,
        StatusCode::OK,
        0,
        "ok",
        json!({"items":items,"permissions":profile.permissions}),
    )
}

async fn create(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    apply(service, id, peer, headers, None, Method::POST, body).await
}

async fn update(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    apply(service, id, peer, headers, Some(path), Method::PUT, body).await
}

async fn change(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    method: Method,
    path: Result<Path<String>, PathRejection>,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    apply(service, id, peer, headers, Some(path), method, body).await
}

enum Write {
    Save(Scheme, u32),
    Status(ChangeInput, bool),
}

impl Write {
    fn version(&self) -> u32 {
        match self {
            Self::Save(_, version) => *version,
            Self::Status(input, _) => input.expected_version,
        }
    }
}

async fn apply(
    service: Service,
    id: RequestId,
    peer: SocketAddr,
    headers: HeaderMap,
    path: Option<Result<Path<String>, PathRejection>>,
    method: Method,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let permission = if path.is_none() {
        "pricing.rule.create"
    } else {
        "pricing.rule.update"
    };
    let profile = match require_permission(&service, &headers, permission).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let target = if let Some(path) = path {
        let Some(target) = path_id(path) else {
            return bad_request(&id, "ID 必须为正整数");
        };
        target
    } else {
        0
    };
    let edit = if target == 0 || method == Method::PUT {
        let input: Input = match resource_input(body) {
            Ok(input) => input,
            Err(message) => return bad_request(&id, message),
        };
        let mut scheme = input.scheme.0;
        scheme.name = scheme.name.trim().to_owned();
        scheme.normalize();
        if let Err(message) = scheme.validate_input() {
            return bad_request(&id, message);
        }
        Write::Save(scheme, input.expected_version)
    } else {
        let input: ChangeInput = match resource_input(body) {
            Ok(input) => input,
            Err(message) => return bad_request(&id, message),
        };
        let remove = method == Method::DELETE;
        if !remove && !matches!(input.status.as_str(), "active" | "disabled") {
            return bad_request(&id, "状态无效");
        }
        Write::Status(input, remove)
    };
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let result = async {
        let mut tx = begin_read_committed(&service.db).await?;
        let current = lock_management_profile(&mut tx, &profile, permission).await?;
        let actor = Actor {
            id: current.id,
            username: &current.username,
            client_ip: &ip,
        };
        let reply = save(&mut tx, &actor, &id, target, edit).await?;
        tx.commit().await?;
        Ok::<_, Error>(reply)
    }
    .await;
    match result {
        Ok(reply) => respond(&id, StatusCode::OK, 0, "ok", reply),
        Err(cause) => error_response(&id, cause),
    }
}

async fn save(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    request: &RequestId,
    mut target: u64,
    edit: Write,
) -> Result<Value, Error> {
    let (before, version) = if target == 0 {
        (
            json!({"ID":0,"Name":"","Remark":"","SpecJSON":null,"DisplayJSON":null,"Status":"","Version":0}),
            1,
        )
    } else {
        read_for_update(tx, target, edit.version()).await?
    };
    let (action, after, reply) = match edit {
        Write::Save(scheme, _) => {
            let spec = first_package_spec(&scheme).map_err(|_| Error::Conflict)?;
            if target == 0 {
                target = sqlx::query(
                    "INSERT INTO pricing_template(name,remark,spec_json,display_json,version) VALUES (?,?,?,?,?)",
                )
                .bind(&scheme.name).bind(&scheme.remark).bind(spec).bind(Json(&scheme.display))
                .bind(version).execute(&mut **tx).await?.last_insert_id();
            } else {
                sqlx::query(
                    "UPDATE pricing_template SET name=?,remark=?,spec_json=?,display_json=?,version=? WHERE id=?",
                )
                .bind(&scheme.name).bind(&scheme.remark).bind(spec).bind(Json(&scheme.display))
                .bind(version).bind(target).execute(&mut **tx).await?;
            }
            (
                "charging_scheme.save",
                json!(scheme),
                json!({"id":target,"version":version}),
            )
        }
        Write::Status(input, remove) => {
            let status = if remove { "disabled" } else { &input.status };
            sqlx::query(
                "UPDATE pricing_template SET status=?,version=?,deleted_at=IF(?,UTC_TIMESTAMP(3),deleted_at) WHERE id=?",
            )
            .bind(status).bind(version).bind(remove).bind(target).execute(&mut **tx).await?;
            ("charging_scheme.status", json!(input), json!({"id":target}))
        }
    };
    audit::append(
        tx,
        actor,
        Change {
            module: "pricing_template",
            action,
            target_id: target,
            request_id: request.as_str(),
            before,
            after,
        },
    )
    .await?;
    Ok(reply)
}

async fn read_for_update(
    tx: &mut Transaction<'_, MySql>,
    target: u64,
    expected: u32,
) -> Result<(Value, u32), Error> {
    let row = sqlx::query(
        "SELECT name,remark,CAST(spec_json AS CHAR) AS spec_json,CAST(display_json AS CHAR) AS display_json,
         CAST(status AS CHAR) AS status,version FROM pricing_template WHERE id=? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(target).fetch_one(&mut **tx).await?;
    let version: u32 = row.try_get("version")?;
    if version != expected {
        return Err(Error::Conflict);
    }
    let next = version.checked_add(1).ok_or(Error::Conflict)?;
    Ok((
        json!({
            "ID":target,"Name":row.try_get::<String,_>("name")?,"Remark":row.try_get::<String,_>("remark")?,
            "SpecJSON":STANDARD.encode(row.try_get::<String,_>("spec_json")?),
            "DisplayJSON":STANDARD.encode(row.try_get::<String,_>("display_json")?),
            "Status":row.try_get::<String,_>("status")?,"Version":version,
        }),
        next,
    ))
}

/// 在发布事务中按共享锁读取当前模板版本及快照。
pub(super) async fn active(
    tx: &mut Transaction<'_, MySql>,
    target: u64,
) -> Result<(u32, Option<Scheme>), sqlx::Error> {
    let (version, Json(spec)) = sqlx::query_as::<_, (u32, Json<Value>)>(
        "SELECT version,spec_json FROM pricing_template
         WHERE id=? AND status='active' AND deleted_at IS NULL FOR SHARE",
    )
    .bind(target)
    .fetch_one(&mut **tx)
    .await?;
    let scheme = serde_json::from_value::<RuleSpec>(spec)
        .ok()
        .and_then(|spec| spec.scheme);
    Ok((version, scheme))
}
