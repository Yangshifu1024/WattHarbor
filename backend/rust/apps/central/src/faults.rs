//! 设备报修、提交事件与用户可见进度。

pub(crate) mod management;

use backend_infra::mysql::begin_read_committed;
use serde::{Deserialize, Serialize};
use sqlx::{MySql, MySqlPool, Row, Transaction, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime};

use crate::paging;

pub(crate) const MAX_NOTE: usize = 2000;

#[derive(Default, Deserialize)]
#[serde(default)]
pub(crate) struct Submission {
    device_id: String,
    #[serde(rename = "port_no")]
    _port_no: u8,
    fault_type: String,
    description: Option<String>,
    images: Option<Vec<String>>,
}

#[derive(Serialize)]
pub(crate) struct Report {
    id: String,
    device_id: String,
    fault_type: String,
    description: Option<String>,
    status: String,
    #[serde(with = "time::serde::rfc3339::option")]
    resolved_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
}

#[derive(Serialize)]
pub(crate) struct Progress {
    event_type: String,
    from_status: Option<String>,
    to_status: Option<String>,
    note: Option<String>,
    #[serde(with = "time::serde::rfc3339")]
    created_at: OffsetDateTime,
}

pub(crate) struct Event<'a> {
    pub report: u64,
    pub kind: &'a str,
    pub previous: &'a str,
    pub next: &'a str,
    pub actor: u64,
    pub assigned_to: Option<u64>,
    pub note: Option<&'a str>,
    pub visible: bool,
}

impl Submission {
    pub(crate) fn validate(&self) -> Result<(), &'static str> {
        if self.device_id.is_empty()
            || self.device_id.len() > 64
            || !matches!(
                self.fault_type.as_str(),
                "mechanical" | "electrical" | "communication" | "display" | "other"
            )
        {
            return Err("设备或故障类型无效");
        }
        if self
            .description
            .as_deref()
            .is_some_and(|note| note.chars().count() > MAX_NOTE)
        {
            return Err("故障描述过长");
        }
        if self.images.as_ref().is_some_and(|images| images.len() > 9) {
            return Err("图片最多 9 张");
        }
        Ok(())
    }

    /// 报告与首条用户可见记录共同提交，允许记录尚未纳管的设备。
    pub(crate) async fn save(&self, db: &MySqlPool, user: u64) -> Result<u64, sqlx::Error> {
        let mut tx = begin_read_committed(db).await?;
        let report = sqlx::query(
            "INSERT INTO device_fault_report (device_id, user_id, report_source, fault_type, description, images_json, status)
             VALUES (?, ?, 'user', ?, ?, ?, 'open')",
        )
        .bind(&self.device_id)
        .bind(user)
        .bind(&self.fault_type)
        .bind(&self.description)
        .bind(Json(&self.images))
        .execute(&mut *tx).await?.last_insert_id();
        append(
            &mut tx,
            Event {
                report,
                kind: "reported",
                previous: "",
                next: "open",
                actor: user,
                assigned_to: Some(user),
                note: Some("用户提交报修"),
                visible: true,
            },
        )
        .await?;
        tx.commit().await?;
        Ok(report)
    }
}

pub(crate) async fn append(
    tx: &mut Transaction<'_, MySql>,
    event: Event<'_>,
) -> Result<(), sqlx::Error> {
    sqlx::query(
        "INSERT INTO device_fault_report_event
         (report_id, actor_id, event_type, from_status, to_status, assigned_to, note, user_visible)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
    )
    .bind(event.report)
    .bind(event.actor)
    .bind(event.kind)
    .bind(event.previous)
    .bind(event.next)
    .bind(event.assigned_to)
    .bind(event.note)
    .bind(event.visible)
    .execute(&mut **tx)
    .await?;
    Ok(())
}

pub(crate) async fn list(
    db: &MySqlPool,
    user: u64,
    page: &paging::Page,
) -> Result<(Vec<Report>, i64), sqlx::Error> {
    let total: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM device_fault_report WHERE user_id = ? AND deleted_at IS NULL",
    )
    .bind(user)
    .fetch_one(db)
    .await?;
    let items = sqlx::query(
        "SELECT id, device_id, CAST(fault_type AS CHAR) AS fault_type, description,
         CAST(status AS CHAR) AS status, resolved_at, created_at FROM device_fault_report
         WHERE user_id = ? AND deleted_at IS NULL ORDER BY id DESC LIMIT ? OFFSET ?",
    )
    .bind(user)
    .bind(page.size)
    .bind(page.offset())
    .try_map(|row: MySqlRow| Report::read(&row))
    .fetch_all(db)
    .await?;
    Ok((items, total))
}

pub(crate) async fn history(
    db: &MySqlPool,
    user: u64,
    report: u64,
) -> Result<Vec<Progress>, sqlx::Error> {
    sqlx::query_scalar::<_, u64>(
        "SELECT id FROM device_fault_report WHERE id = ? AND user_id = ? AND deleted_at IS NULL",
    )
    .bind(report)
    .bind(user)
    .fetch_one(db)
    .await?;
    sqlx::query(
        "SELECT CAST(e.event_type AS CHAR) AS event_type, e.from_status, e.to_status, e.note, e.created_at
         FROM device_fault_report_event e JOIN device_fault_report r ON r.id = e.report_id
         WHERE r.id = ? AND r.user_id = ? AND r.deleted_at IS NULL AND e.user_visible = TRUE ORDER BY e.id ASC",
    ).bind(report).bind(user).try_map(|row: MySqlRow| Progress::read(&row)).fetch_all(db).await
}

impl Report {
    fn read(row: &MySqlRow) -> Result<Self, sqlx::Error> {
        Ok(Self {
            id: row.try_get::<u64, _>("id")?.to_string(),
            device_id: row.try_get("device_id")?,
            fault_type: row.try_get("fault_type")?,
            description: row.try_get("description")?,
            status: row.try_get("status")?,
            resolved_at: row
                .try_get::<Option<PrimitiveDateTime>, _>("resolved_at")?
                .map(PrimitiveDateTime::assume_utc),
            created_at: row
                .try_get::<PrimitiveDateTime, _>("created_at")?
                .assume_utc(),
        })
    }
}

impl Progress {
    fn read(row: &MySqlRow) -> Result<Self, sqlx::Error> {
        Ok(Self {
            event_type: row.try_get("event_type")?,
            from_status: row.try_get("from_status")?,
            to_status: row.try_get("to_status")?,
            note: row.try_get("note")?,
            created_at: row
                .try_get::<PrimitiveDateTime, _>("created_at")?
                .assume_utc(),
        })
    }
}
