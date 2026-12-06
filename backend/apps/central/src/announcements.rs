//! 公告查询及发布持久化，沿用当前数据和可见范围。

use axum::{
    Extension, Router,
    extract::{RawQuery, State},
    http::StatusCode,
    response::Response,
    routing::get,
};
use backend_infra::http::{RequestId, bad_request, respond};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime, UtcOffset};

use crate::paging;

#[derive(Serialize)]
pub(crate) struct Public {
    id: u64,
    title: String,
    content: String,
    #[serde(with = "time::serde::rfc3339")]
    start_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    end_at: Option<OffsetDateTime>,
}

#[derive(Serialize)]
pub(crate) struct Admin {
    #[serde(flatten)]
    public: Public,
    scope: String,
    target_ids: Value,
    status: String,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct Publish {
    title: String,
    content: String,
    scope: String,
    target_ids: Option<Vec<String>>,
    #[serde(with = "time::serde::rfc3339::option")]
    start_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    end_at: Option<OffsetDateTime>,
}

const ACTIVE_FILTER: &str = "deleted_at IS NULL AND status = 'published' \
     AND start_at <= UTC_TIMESTAMP(3) AND (end_at IS NULL OR end_at >= UTC_TIMESTAMP(3))";

pub(crate) fn router(db: MySqlPool) -> Router {
    Router::new()
        .route("/api/v1/user/announcement/list", get(public))
        .with_state(db)
}

async fn public(
    State(db): State<MySqlPool>,
    Extension(id): Extension<RequestId>,
    RawQuery(raw): RawQuery,
) -> Response {
    let page = match paging::read(raw.as_deref().unwrap_or_default(), 20) {
        Ok(page) => page,
        Err(message) => return bad_request(&id, message, &[]),
    };
    match tokio::try_join!(
        active(&db, page.size, page.offset(), None),
        count_global(&db),
    ) {
        Ok((items, total)) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"items": items, "page": page.number, "page_size": page.size, "total": total}),
        ),
        Err(cause) => {
            tracing::warn!(%cause, "公开公告查询未完成");
            respond(
                &id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "公告暂时无法读取",
                Value::Null,
            )
        }
    }
}

/// 统计当前有效的全局公告总数，与公开分页查询共用同一生效过滤条件。
async fn count_global(db: &MySqlPool) -> Result<i64, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new("SELECT COUNT(*) FROM announcement WHERE ");
    query.push(ACTIVE_FILTER).push(" AND scope = 'global'");
    query.build().fetch_one(db).await?.try_get(0)
}

/// 按全局或指定站点范围筛选有效公告并分页。
/// 公开列表（station 为 None）直接在 SQL 过滤全局公告，避免混入站点公告导致 LIMIT/OFFSET 分页偏移。
pub(crate) async fn active(
    db: &MySqlPool,
    limit: u32,
    offset: u32,
    station: Option<u64>,
) -> Result<Vec<Public>, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT id, title, content, CAST(scope AS CHAR) AS scope, target_ids, start_at, end_at FROM announcement WHERE ",
    );
    query.push(ACTIVE_FILTER);
    if station.is_some() {
        query.push(" AND scope IN ('global', 'station')");
    } else {
        query.push(" AND scope = 'global'");
    }
    query
        .push(" ORDER BY start_at DESC, id DESC LIMIT ")
        .push_bind(limit)
        .push(" OFFSET ")
        .push_bind(offset);
    let station = station.map(|id| id.to_string());
    let items = query
        .build()
        .try_map(|row: MySqlRow| {
            let scope: &str = row.try_get("scope")?;
            let visible = match (scope, station.as_deref()) {
                ("global", _) => true,
                ("station", Some(id)) => {
                    let targets: Option<Json<Value>> = row.try_get("target_ids")?;
                    targets
                        .as_ref()
                        .and_then(|Json(ids)| ids.as_array())
                        .is_some_and(|ids| {
                            ids.iter().all(|value| value.is_string() || value.is_null())
                                && ids.iter().any(|value| value.as_str() == Some(id))
                        })
                }
                _ => false,
            };
            visible.then(|| read_public(&row)).transpose()
        })
        .fetch_all(db)
        .await?;
    Ok(items.into_iter().flatten().collect())
}

pub(crate) async fn list(db: &MySqlPool) -> Result<Vec<Admin>, sqlx::Error> {
    sqlx::query(
        "SELECT id, title, content, CAST(scope AS CHAR) AS scope, target_ids,
         CAST(status AS CHAR) AS status, start_at, end_at FROM announcement
         WHERE deleted_at IS NULL ORDER BY id DESC",
    )
    .try_map(|row: MySqlRow| {
        Ok(Admin {
            public: read_public(&row)?,
            scope: row.try_get("scope")?,
            status: row.try_get("status")?,
            target_ids: row
                .try_get::<Option<Json<Value>>, _>("target_ids")?
                .map_or(Value::Null, |Json(value)| value),
        })
    })
    .fetch_all(db)
    .await
}

impl Publish {
    pub(crate) fn validate(&self) -> Result<OffsetDateTime, &'static str> {
        const REQUIRED: &str = "请填写标题、内容、有效时间和公告目标";
        let start = self
            .start_at
            .filter(|start| start.unix_timestamp() != -62_135_596_800)
            .ok_or(REQUIRED)?;
        let targets = self.target_ids.as_deref().unwrap_or_default();
        if !valid_text(&self.title, 128)
            || !valid_text(&self.content, 20_000)
            || !matches!(self.scope.as_str(), "global" | "station" | "city")
            || self.end_at.is_some_and(|end| end <= start)
            || (self.scope != "global" && targets.is_empty())
        {
            return Err(REQUIRED);
        }
        if targets.len() > 100 {
            return Err("公告目标最多 100 项");
        }
        if targets.iter().any(|target| !valid_text(target, 64)) {
            return Err("公告目标无效");
        }
        Ok(start)
    }

    pub(crate) async fn insert(
        &self,
        tx: &mut Transaction<'_, MySql>,
        actor: u64,
        start: OffsetDateTime,
    ) -> Result<u64, sqlx::Error> {
        let result = sqlx::query(
            "INSERT INTO announcement (title, content, scope, target_ids, start_at, end_at, status, created_by)
             VALUES (?, ?, ?, ?, ?, ?, 'published', ?)",
        )
        .bind(&self.title)
        .bind(&self.content)
        .bind(&self.scope)
        .bind(Json(&self.target_ids))
        .bind(utc(start))
        .bind(self.end_at.map(utc))
        .bind(actor)
        .execute(&mut **tx)
        .await?;
        Ok(result.last_insert_id())
    }

    pub(crate) fn audit(&self, actor: u64) -> Result<Value, serde_json::Error> {
        let mut after = serde_json::to_value(self)?;
        after["target_ids"] = json!(serde_json::to_string(&self.target_ids)?);
        after["status"] = json!("published");
        after["created_by"] = json!(actor);
        Ok(after)
    }
}

fn valid_text(value: &str, max: usize) -> bool {
    !value.trim().is_empty() && value.chars().count() <= max
}

fn read_public(row: &MySqlRow) -> Result<Public, sqlx::Error> {
    Ok(Public {
        id: row.try_get("id")?,
        title: row.try_get("title")?,
        content: row.try_get("content")?,
        start_at: row
            .try_get::<PrimitiveDateTime, _>("start_at")?
            .assume_utc(),
        end_at: row
            .try_get::<Option<PrimitiveDateTime>, _>("end_at")?
            .map(PrimitiveDateTime::assume_utc),
    })
}

fn utc(at: OffsetDateTime) -> PrimitiveDateTime {
    let at = at.to_offset(UtcOffset::UTC);
    PrimitiveDateTime::new(at.date(), at.time())
}

#[cfg(test)]
mod tests {
    use super::*;
    use time::Duration;

    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn public_global_paging_excludes_station_and_inactive_rows_without_overlap()
    -> anyhow::Result<()> {
        let db = crate::test_db::single_connection().await?;
        sqlx::query(
            "CREATE TEMPORARY TABLE announcement AS SELECT * FROM central_db.announcement LIMIT 0",
        )
        .execute(&db)
        .await?;

        let now = OffsetDateTime::now_utc();
        let insert_row = |id: u64,
                          title: &'static str,
                          scope: &'static str,
                          targets: Option<Value>,
                          status: &'static str,
                          start: OffsetDateTime,
                          end: Option<OffsetDateTime>,
                          deleted: Option<OffsetDateTime>| {
            let db = db.clone();
            async move {
                sqlx::query(
                    "INSERT INTO announcement (id, title, content, scope, target_ids, start_at, end_at, status, created_by, deleted_at) \
                     VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?)",
                )
                .bind(id)
                .bind(title)
                .bind("正文")
                .bind(scope)
                .bind(targets.map(Json))
                .bind(utc(start))
                .bind(end.map(utc))
                .bind(status)
                .bind(deleted.map(utc))
                .execute(&db)
                .await
            }
        };

        let same_start = now - Duration::hours(3);
        // 4 条有效全局公告（102 与 103 共享同一开始时间，检验 id DESC 次级排序）。
        insert_row(
            101,
            "全局-最早",
            "global",
            None,
            "published",
            now - Duration::hours(4),
            None,
            None,
        )
        .await?;
        insert_row(
            102,
            "全局-同刻低ID",
            "global",
            None,
            "published",
            same_start,
            Some(now + Duration::hours(2)),
            None,
        )
        .await?;
        insert_row(
            103,
            "全局-同刻高ID",
            "global",
            None,
            "published",
            same_start,
            None,
            None,
        )
        .await?;
        insert_row(
            104,
            "全局-最新",
            "global",
            None,
            "published",
            now - Duration::hours(2),
            Some(now + Duration::hours(2)),
            None,
        )
        .await?;

        // 5 条更新的生效站点公告（故意排在全局公告之前，确认不会挤压或短缺全局分页窗口）。
        for (id, targets) in [
            (201, json!(["42"])),
            (202, json!(["42", "7"])),
            (203, json!(["99"])),
            (204, json!(["99"])),
            (205, json!(["99"])),
        ] {
            insert_row(
                id,
                "站点公告",
                "station",
                Some(targets),
                "published",
                now - Duration::hours(1),
                None,
                None,
            )
            .await?;
        }

        // 1 条城市公告及草稿、过期、未生效、软删除全局公告，均不得进入公开列表与总数。
        insert_row(
            301,
            "城市公告",
            "city",
            Some(json!(["Beijing"])),
            "published",
            now - Duration::hours(1),
            None,
            None,
        )
        .await?;
        insert_row(
            401,
            "草稿全局",
            "global",
            None,
            "draft",
            now - Duration::hours(1),
            None,
            None,
        )
        .await?;
        insert_row(
            402,
            "过期全局",
            "global",
            None,
            "published",
            now - Duration::hours(5),
            Some(now - Duration::hours(1)),
            None,
        )
        .await?;
        insert_row(
            403,
            "未来全局",
            "global",
            None,
            "published",
            now + Duration::hours(2),
            None,
            None,
        )
        .await?;
        insert_row(
            404,
            "软删全局",
            "global",
            None,
            "published",
            now - Duration::hours(1),
            None,
            Some(now - Duration::minutes(10)),
        )
        .await?;

        assert_eq!(count_global(&db).await?, 4);

        let page1 = active(&db, 2, 0, None).await?;
        let page2 = active(&db, 2, 2, None).await?;
        let page3 = active(&db, 2, 4, None).await?;

        assert_eq!(
            page1.iter().map(|item| item.id).collect::<Vec<_>>(),
            vec![104, 103]
        );
        assert_eq!(
            page2.iter().map(|item| item.id).collect::<Vec<_>>(),
            vec![102, 101]
        );
        assert!(page3.is_empty());

        // 站点详情继续保留全局公告 + 命中该站点的站点公告。
        let station42 = active(&db, 50, 0, Some(42)).await?;
        assert_eq!(
            station42.iter().map(|item| item.id).collect::<Vec<_>>(),
            vec![202, 201, 104, 103, 102, 101]
        );

        Ok(())
    }
}
