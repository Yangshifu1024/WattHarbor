//! 设备告警的范围查询和认领，保留首次认领人及审计。

use std::net::SocketAddr;

use axum::{
    Extension, Router,
    extract::{ConnectInfo, Path, State, rejection::PathRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
    routing::{get, post},
};
use backend_infra::{
    http::{RequestId, respond},
    mysql::begin_read_committed,
};
use serde::Serialize;
use serde_json::{Value, json};
use sqlx::{MySql, QueryBuilder, Row, mysql::MySqlRow};
use time::{Date, OffsetDateTime};

use super::{
    Service, bad_request, client_ip, failure, repo::lock_management_profile, require_permission,
    resource::path_id,
};
use crate::{
    audit::{self, Actor, Change},
    scope::DataScope,
};

pub(super) fn routes() -> Router<Service> {
    Router::new()
        .route("/api/v1/admin/alerts", get(list))
        .route("/api/v1/admin/alerts/{id}/ack", post(acknowledge))
}

#[derive(Serialize)]
struct Alert {
    id: u64,
    device_id: String,
    severity: String,
    metric: String,
    status: String,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
}

impl Alert {
    fn decode(row: MySqlRow) -> Result<Self, sqlx::Error> {
        Ok(Self {
            id: row.try_get("id")?,
            device_id: row.try_get("device_id")?,
            severity: row.try_get("severity")?,
            metric: row.try_get("metric")?,
            status: row.try_get("status")?,
            created_at: row.try_get("created_at")?,
        })
    }
}

async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
) -> Response {
    let profile = match require_permission(&service, &headers, "alert.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let result = async {
        let scope = DataScope::read(&service.db, profile.id).await?;
        let mut query = QueryBuilder::<MySql>::new(
            "SELECT a.id,a.device_id,CAST(a.severity AS CHAR) AS severity,a.metric,
             CAST(a.status AS CHAR) AS status,a.created_at FROM alert_event a",
        );
        if !scope.unrestricted {
            query.push(" JOIN device_meta d ON d.live_device_id=a.device_id WHERE TRUE");
            scope.stations(&mut query, "d.station_id");
            scope.vendors(&mut query, "d.vendor_id");
        }
        query
            .push(" ORDER BY a.id DESC")
            .build()
            .try_map(Alert::decode)
            .fetch_all(&service.db)
            .await
    }
    .await;
    match result {
        Ok(items) => respond(&id, StatusCode::OK, 0, "ok", json!({"items":items})),
        Err(cause) => storage(&id, cause),
    }
}

async fn acknowledge(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    const PERMISSION: &str = "alert.ack";
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(target) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let mut tx = match begin_read_committed(&service.db).await {
        Ok(tx) => tx,
        Err(cause) => return storage(&id, cause),
    };
    let current = match lock_management_profile(&mut tx, &profile, PERMISSION).await {
        Ok(profile) => profile,
        Err(super::Error::Database(cause)) => return storage(&id, cause),
        Err(cause) => return failure(&id, cause),
    };
    let locked = async {
        let row: (String, String, Date) = sqlx::query_as(
            "SELECT device_id,CAST(status AS CHAR),created_month FROM alert_event
             WHERE id=? LIMIT 1 FOR UPDATE",
        )
        .bind(target)
        .fetch_one(&mut *tx)
        .await?;
        let scope = DataScope::lock(&mut tx, current.id).await?;
        if !scope.unrestricted {
            let mut check =
                QueryBuilder::<MySql>::new("SELECT id FROM device_meta WHERE live_device_id=");
            check.push_bind(&row.0);
            scope.stations(&mut check, "station_id");
            scope.vendors(&mut check, "vendor_id");
            check
                .push(" FOR SHARE")
                .build_query_scalar::<u64>()
                .fetch_one(&mut *tx)
                .await?;
        }
        Ok(row)
    }
    .await;
    let (_, status, month) = match locked {
        Ok(row) => row,
        Err(cause) => return storage(&id, cause),
    };
    if status == "active" {
        let ip = client_ip(peer, &headers, &service.trusted).to_string();
        let result =
            async {
                sqlx::query(
                "UPDATE alert_event SET status='acknowledged',acked_by=?,acked_at=UTC_TIMESTAMP(3)
                 WHERE id=? AND created_month=?",
            )
            .bind(current.id).bind(target).bind(month).execute(&mut *tx).await?;
                audit::append(
                    &mut tx,
                    &Actor {
                        id: current.id,
                        username: &current.username,
                        client_ip: &ip,
                    },
                    Change {
                        module: "alert",
                        action: "ack",
                        target_id: target,
                        request_id: id.as_str(),
                        before: json!({"status":"active"}),
                        after: json!({"status":"acknowledged"}),
                    },
                )
                .await?;
                tx.commit().await
            }
            .await;
        if let Err(cause) = result {
            return storage(&id, cause);
        }
    } else if status != "acknowledged" {
        return respond(
            &id,
            StatusCode::CONFLICT,
            2009,
            "当前记录状态不允许此操作，请刷新后重试",
            Value::Null,
        );
    }
    respond(&id, StatusCode::OK, 0, "ok", json!({"acknowledged":true}))
}

fn storage(id: &RequestId, cause: sqlx::Error) -> Response {
    if matches!(cause, sqlx::Error::RowNotFound) {
        return respond(
            id,
            StatusCode::NOT_FOUND,
            1004,
            "记录不存在或已删除",
            Value::Null,
        );
    }
    tracing::warn!(%cause, "告警资料暂不可读或未能保存");
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "数据暂时无法读取或保存，请稍后重试",
        Value::Null,
    )
}
