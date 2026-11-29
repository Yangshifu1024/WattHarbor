//! 以告警所在月份和最新事件键限定持久化更新。

use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow};
use time::{Date, OffsetDateTime};

use super::Report;

pub(super) struct Alert {
    id: u64,
    month: Date,
    pub device_id: String,
    pub metric: String,
    pub event_id: Option<String>,
    pub status: String,
    pub created_at: OffsetDateTime,
    pub resolved_at: Option<OffsetDateTime>,
}

const COLUMNS: &str =
    "SELECT id,created_month,device_id,metric,event_id,CAST(status AS CHAR) AS status,
 created_at,resolved_at FROM alert_event";

fn alert(row: MySqlRow) -> Result<Alert, sqlx::Error> {
    Ok(Alert {
        id: row.try_get("id")?,
        month: row.try_get("created_month")?,
        device_id: row.try_get("device_id")?,
        metric: row.try_get("metric")?,
        event_id: row.try_get("event_id")?,
        status: row.try_get("status")?,
        created_at: row.try_get("created_at")?,
        resolved_at: row.try_get("resolved_at")?,
    })
}

pub(super) async fn latest(
    tx: &mut Transaction<'_, MySql>,
    device: &str,
    metric: &str,
) -> Result<Option<Alert>, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(COLUMNS);
    query
        .push(" WHERE device_id=")
        .push_bind(device)
        .push(" AND metric=")
        .push_bind(metric)
        .push(" AND rule_id IS NULL ORDER BY created_at DESC,id DESC LIMIT 1 FOR UPDATE")
        .build()
        .try_map(alert)
        .fetch_optional(&mut **tx)
        .await
}

pub(super) async fn insert(
    tx: &mut Transaction<'_, MySql>,
    report: &Report,
    at: OffsetDateTime,
    metric: &str,
    severity: &str,
    note: &str,
    code: u8,
) -> Result<(), sqlx::Error> {
    let month = at.date().replace_day(1).expect("月份第一天有效");
    sqlx::query(
        "INSERT INTO alert_event(device_id,metric,severity,value,status,note,event_id,created_at,created_month)
         VALUES (?,?,?,?,'active',?,?,?,?)",
    )
    .bind(&report.device_id).bind(metric).bind(severity).bind(code).bind(note).bind(&report.event_key)
    .bind(at).bind(month).execute(&mut **tx).await?;
    Ok(())
}

pub(super) async fn advance(
    tx: &mut Transaction<'_, MySql>,
    alert: &Alert,
    key: &str,
    code: u8,
) -> Result<(), sqlx::Error> {
    sqlx::query("UPDATE alert_event SET event_id=?,value=? WHERE id=? AND created_month=?")
        .bind(key)
        .bind(code)
        .bind(alert.id)
        .bind(alert.month)
        .execute(&mut **tx)
        .await?;
    Ok(())
}

pub(super) async fn recoverable(db: &MySqlPool) -> Result<Vec<Alert>, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new(COLUMNS);
    query
        .push(
            " WHERE rule_id IS NULL AND status IN ('active','acknowledged')
        AND (metric IN ('smoke','high_temperature','device_fault') OR metric LIKE 'port_fault_%')",
        )
        .build()
        .try_map(alert)
        .fetch_all(db)
        .await
}

pub(super) async fn resolve(
    db: &MySqlPool,
    alert: &Alert,
    key: &str,
    time: OffsetDateTime,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "UPDATE alert_event SET status='auto_resolved',resolved_at=?
        WHERE id=? AND created_month=? AND event_id=? AND status IN ('active','acknowledged')",
    )
    .bind(time)
    .bind(alert.id)
    .bind(alert.month)
    .bind(key)
    .execute(db)
    .await?;
    Ok(())
}
