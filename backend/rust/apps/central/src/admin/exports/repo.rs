//! 导出记录保留原筛选文本和时间，服务器路径不进入公开响应。

use serde::Serialize;
use sqlx::{Executor, MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow};
use time::OffsetDateTime;

use crate::paging::Page;

const COLUMNS: &str = "SELECT id,task_no,resource,CAST(file_format AS CHAR) AS file_format,
 CAST(status AS CHAR) AS status,requested_by,CAST(filter_json AS CHAR) AS filter_json,
 row_count,file_path,error_msg,expires_at,created_at,completed_at FROM export_task";

#[derive(Serialize)]
pub(super) struct Task {
    pub id: u64,
    pub task_no: String,
    pub resource: String,
    pub file_format: String,
    pub status: String,
    pub requested_by: u64,
    pub filter_json: Option<String>,
    pub row_count: u32,
    #[serde(skip)]
    pub file_path: Option<String>,
    error_msg: Option<String>,
    #[serde(with = "time::serde::rfc3339::option")]
    pub expires_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    completed_at: Option<OffsetDateTime>,
}

fn task(row: MySqlRow) -> Result<Task, sqlx::Error> {
    Ok(Task {
        id: row.try_get("id")?,
        task_no: row.try_get("task_no")?,
        resource: row.try_get("resource")?,
        file_format: row.try_get("file_format")?,
        status: row.try_get("status")?,
        requested_by: row.try_get("requested_by")?,
        filter_json: row.try_get("filter_json")?,
        row_count: row.try_get("row_count")?,
        file_path: row.try_get("file_path")?,
        error_msg: row.try_get("error_msg")?,
        expires_at: row.try_get("expires_at")?,
        created_at: row.try_get("created_at")?,
        completed_at: row.try_get("completed_at")?,
    })
}

pub(super) async fn list(
    db: &MySqlPool,
    page: &Page,
    status: &str,
) -> Result<(Vec<Task>, i64), sqlx::Error> {
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*) FROM export_task");
    let mut rows = QueryBuilder::<MySql>::new(COLUMNS);
    if !status.is_empty() {
        for query in [&mut count, &mut rows] {
            query.push(" WHERE status=").push_bind(status);
        }
    }
    let total = count.build_query_scalar().fetch_one(db).await?;
    let items = rows
        .push(" ORDER BY id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset())
        .build()
        .try_map(task)
        .fetch_all(db)
        .await?;
    Ok((items, total))
}

pub(super) async fn by_id<'a>(
    db: impl Executor<'a, Database = MySql>,
    id: u64,
    lock: bool,
) -> Result<Task, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(COLUMNS);
    query.push(" WHERE id=").push_bind(id);
    if lock {
        query.push(" FOR UPDATE");
    }
    query.build().try_map(task).fetch_one(db).await
}

pub(super) async fn by_number<'a>(
    db: impl Executor<'a, Database = MySql>,
    number: &str,
    lock: bool,
) -> Result<Task, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(COLUMNS);
    query.push(" WHERE task_no=").push_bind(number);
    if lock {
        query.push(" FOR UPDATE");
    }
    query.build().try_map(task).fetch_one(db).await
}

pub(super) async fn mask(
    tx: &mut Transaction<'_, MySql>,
    role: u64,
    resource: &str,
) -> Result<Vec<String>, sqlx::Error> {
    sqlx::query_scalar(
        "SELECT field FROM admin_field_mask WHERE role_id=? AND resource=? FOR SHARE",
    )
    .bind(role)
    .bind(resource)
    .fetch_all(&mut **tx)
    .await
}
