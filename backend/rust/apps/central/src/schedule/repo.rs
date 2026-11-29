//! 定时任务与日志保留在原 Worker 表。领取与完成均核对租约。

use anyhow::{Context, Result, ensure};
use sqlx::{FromRow, MySql, MySqlPool, QueryBuilder, Row, mysql::MySqlRow};
use time::{Date, Duration, OffsetDateTime};

use super::plan::Plan;

const TASK: &str =
    "SELECT id,task_code,cron_expr,enabled,next_run_at,consecutive_fail_count FROM scheduled_task";

pub(super) struct Task {
    pub id: u64,
    pub task_code: String,
    cron_expr: String,
    pub enabled: bool,
    pub next_run_at: Option<OffsetDateTime>,
    pub consecutive_fail_count: u32,
}

impl FromRow<'_, MySqlRow> for Task {
    fn from_row(row: &MySqlRow) -> sqlx::Result<Self> {
        Ok(Self {
            id: row.try_get("id")?,
            task_code: row.try_get("task_code")?,
            cron_expr: row.try_get("cron_expr")?,
            enabled: row.try_get("enabled")?,
            next_run_at: row.try_get("next_run_at")?,
            consecutive_fail_count: row.try_get("consecutive_fail_count")?,
        })
    }
}

pub(super) struct Execution {
    pub started_at: OffsetDateTime,
    pub finished_at: Option<OffsetDateTime>,
    pub status: String,
    pub error_msg: Option<String>,
}

impl FromRow<'_, MySqlRow> for Execution {
    fn from_row(row: &MySqlRow) -> sqlx::Result<Self> {
        Ok(Self {
            started_at: row.try_get("started_at")?,
            finished_at: row.try_get("finished_at")?,
            status: row.try_get("status")?,
            error_msg: row.try_get("error_msg")?,
        })
    }
}

pub(super) struct Claim {
    task: Task,
    lease: String,
    log_id: u64,
    month: Date,
    plan: Plan,
}

pub(super) async fn by_code(db: &MySqlPool, code: &str) -> Result<Option<Task>> {
    Ok(sqlx::query_as("SELECT id,task_code,cron_expr,enabled,next_run_at,consecutive_fail_count FROM scheduled_task WHERE task_code=?")
        .bind(code)
        .fetch_optional(db)
        .await?)
}

pub(super) async fn due<'a>(
    db: &MySqlPool,
    codes: impl Iterator<Item = &'a str>,
    now: OffsetDateTime,
) -> Result<Vec<Task>> {
    let mut query = QueryBuilder::<MySql>::new(TASK);
    query
        .push(" WHERE enabled=1 AND next_run_at<=")
        .push_bind(now)
        .push(" AND (lease_until IS NULL OR lease_until<")
        .push_bind(now)
        .push(") AND task_code IN (");
    let mut names = query.separated(",");
    for code in codes {
        names.push_bind(code);
    }
    query.push(") ORDER BY next_run_at,id LIMIT 10");
    Ok(query.build_query_as().fetch_all(db).await?)
}

pub(super) async fn last(db: &MySqlPool, code: &str) -> Result<Option<Execution>> {
    Ok(sqlx::query_as(
        "SELECT started_at,finished_at,CAST(status AS CHAR) AS status,error_msg FROM task_execution_log
         WHERE task_code=? ORDER BY started_at DESC,id DESC LIMIT 1",
    )
    .bind(code)
    .fetch_optional(db)
    .await?)
}

pub(super) async fn claim(
    db: &MySqlPool,
    id: u64,
    force: bool,
    reason: Option<&str>,
) -> Result<Option<Claim>> {
    let mut tx = db.begin().await?;
    let Some(task): Option<Task> = sqlx::query_as("SELECT id,task_code,cron_expr,enabled,next_run_at,consecutive_fail_count FROM scheduled_task WHERE id=? FOR UPDATE")
        .bind(id)
        .fetch_optional(&mut *tx)
        .await?
    else {
        return Ok(None);
    };
    let plan = Plan::parse(&task.cron_expr).context("定时任务 cron 无效")?;
    let now = OffsetDateTime::now_utc();
    let lease = uuid::Uuid::new_v4().to_string();
    let changed = sqlx::query(
        "UPDATE scheduled_task SET lease_token=?,lease_until=?
         WHERE id=? AND (lease_until IS NULL OR lease_until<?)
         AND (? OR enabled=1) AND (? OR next_run_at<=?)",
    )
    .bind(&lease)
    .bind(now + Duration::minutes(2))
    .bind(id)
    .bind(now)
    .bind(force)
    .bind(reason.is_some())
    .bind(now)
    .execute(&mut *tx)
    .await?;
    if changed.rows_affected() == 0 {
        return Ok(None);
    }
    sqlx::query(
        "UPDATE task_execution_log SET status='failed',finished_at=?,error_msg='worker stopped before completion'
         WHERE task_code=? AND status='running' AND started_at<?"
    ).bind(now).bind(&task.task_code).bind(now - Duration::minutes(2)).execute(&mut *tx).await?;
    let month = Date::from_calendar_date(now.year(), now.month(), 1)?;
    let log_id = sqlx::query(
        "INSERT INTO task_execution_log(task_code,started_at,created_month,status,triggered_by,trigger_reason)
         VALUES (?,?,?,'running',?,?)"
    ).bind(&task.task_code).bind(now).bind(month)
     .bind(if reason.is_some() { "admin_api" } else { "cron" }).bind(reason.unwrap_or_default())
     .execute(&mut *tx).await?.last_insert_id();
    tx.commit().await?;
    Ok(Some(Claim {
        task,
        lease,
        log_id,
        month,
        plan,
    }))
}

pub(super) async fn finish(
    db: &MySqlPool,
    claim: Claim,
    rows: u64,
    error: Option<&str>,
) -> Result<()> {
    let now = OffsetDateTime::now_utc();
    let failures = if error.is_some() {
        claim.task.consecutive_fail_count.saturating_add(1)
    } else {
        0
    };
    let mut tx = db.begin().await?;
    let changed = sqlx::query(
        "UPDATE scheduled_task SET last_run_at=?,next_run_at=?,consecutive_fail_count=?,
         enabled=IF(? >= 5,0,enabled),lease_token=NULL,lease_until=NULL WHERE id=? AND lease_token=?"
    ).bind(now).bind(claim.plan.next(now)).bind(failures).bind(failures)
     .bind(claim.task.id).bind(claim.lease).execute(&mut *tx).await?;
    ensure!(changed.rows_affected() == 1, "定时任务租约已被接管");
    let log = sqlx::query(
        "UPDATE task_execution_log SET finished_at=?,status=?,affected_rows=?,error_msg=?
         WHERE id=? AND created_month=? AND status='running'",
    )
    .bind(now)
    .bind(if error.is_some() { "failed" } else { "success" })
    .bind(rows)
    .bind(error)
    .bind(claim.log_id)
    .bind(claim.month)
    .execute(&mut *tx)
    .await?;
    ensure!(log.rows_affected() == 1, "定时任务执行记录不可更新");
    tx.commit().await?;
    Ok(())
}

pub(super) async fn cleanup(db: &MySqlPool) -> sqlx::Result<()> {
    sqlx::query(
        "DELETE FROM task_execution_log
         WHERE (status='success' AND affected_rows=0 AND finished_at<UTC_TIMESTAMP(3)-INTERVAL 1 DAY)
         OR (status IN ('success','failed','partial') AND finished_at<UTC_TIMESTAMP(3)-INTERVAL 30 DAY)
         LIMIT 1000"
    ).execute(db).await?;
    Ok(())
}
