//! 后台审计的全局分页，保留原始快照文本。

use std::borrow::Cow;

use axum::{
    Extension,
    extract::{RawQuery, State},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use serde::Serialize;
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row};
use time::{OffsetDateTime, PrimitiveDateTime, UtcDateTime};

use super::{Service, bad_request, failure, require_permission};
use crate::{database_time, paging};

struct Filter<'a> {
    module: Cow<'a, str>,
    action: Cow<'a, str>,
    actor: Cow<'a, str>,
    target: Cow<'a, str>,
    from: Option<UtcDateTime>,
    to: Option<UtcDateTime>,
}

#[derive(Serialize)]
struct Entry {
    id: u64,
    actor_id: u64,
    actor_name: String,
    module: String,
    action: String,
    target_type: Option<String>,
    target_id: Option<String>,
    request_id: Option<String>,
    client_ip: Option<String>,
    before_json: Option<String>,
    after_json: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
}

pub(super) async fn list(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    RawQuery(raw): RawQuery,
) -> Response {
    if let Err(cause) = require_permission(&service, &headers, "audit.read").await {
        return failure(&id, cause);
    }
    let raw = raw.as_deref().unwrap_or_default();
    let page = match paging::read_limit(raw, 20, 1_000_000) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message),
    };
    let query = |key| paging::query(raw, key).unwrap_or_default();
    if query("keyword").trim().chars().count() > 128 || !query("status").is_empty() {
        return bad_request(&id, "关键词过长或状态无效");
    }
    let (Ok(from), Ok(to)) = (
        database_time::parse(&query("from")),
        database_time::parse(&query("to")),
    ) else {
        return bad_request(&id, "时间须为 RFC 3339 格式");
    };
    let filter = Filter {
        module: query("module"),
        action: query("action"),
        actor: query("actor"),
        target: query("target_type"),
        from,
        to,
    };
    match read(&service.db, &page, filter).await {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({
                "items":items,"total":total,"page":page.number,"page_size":page.size,
            }),
        ),
        Err(cause) => {
            tracing::warn!(%cause,"后台审计读取未完成");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
                Value::Null,
            )
        }
    }
}

async fn read(
    pool: &MySqlPool,
    page: &paging::Page,
    filter: Filter<'_>,
) -> Result<(Vec<Entry>, i64), sqlx::Error> {
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    let mut rows=QueryBuilder::<MySql>::new(
        "SELECT id,actor_id,actor_name,module,action,target_type,target_id,request_id,client_ip,
         CAST(before_json AS CHAR) AS before_json,CAST(after_json AS CHAR) AS after_json,created_at",
    );
    let actor_pattern = paging::like_pattern(&filter.actor);
    for query in [&mut count, &mut rows] {
        query.push(" FROM audit_log WHERE 1=1");
        for (clause, value) in [
            (" AND module=", &filter.module),
            (" AND action=", &filter.action),
            (" AND target_type=", &filter.target),
        ] {
            if !value.is_empty() {
                query.push(clause).push_bind(value.as_ref());
            }
        }
        if !filter.actor.is_empty() {
            query
                .push(" AND actor_name LIKE ")
                .push_bind(&actor_pattern)
                .push(" ESCAPE '!'");
        }
        if let Some(from) = filter.from {
            query
                .push(" AND created_at>=")
                .push_bind(database_time::mysql_date(from));
        }
        if let Some(to) = filter.to {
            query
                .push(" AND created_at<=")
                .push_bind(database_time::mysql_date(to));
        }
    }
    let total = count.build_query_scalar().fetch_one(pool).await?;
    let rows = rows
        .push(" ORDER BY id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(|row| {
            Ok(Entry {
                id: row.try_get("id")?,
                actor_id: row.try_get("actor_id")?,
                actor_name: row
                    .try_get::<Option<String>, _>("actor_name")?
                    .unwrap_or_default(),
                module: row.try_get("module")?,
                action: row.try_get("action")?,
                target_type: row.try_get("target_type")?,
                target_id: row.try_get("target_id")?,
                request_id: row.try_get("request_id")?,
                client_ip: row.try_get("client_ip")?,
                before_json: row.try_get("before_json")?,
                after_json: row.try_get("after_json")?,
                created_at: row
                    .try_get::<PrimitiveDateTime, _>("created_at")?
                    .assume_utc(),
            })
        })
        .fetch_all(pool)
        .await?;
    Ok((rows, total))
}
