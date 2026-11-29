//! 后台工单范围、指派及顺序流转。

use backend_infra::mysql::begin_read_committed;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row, Transaction, mysql::MySqlRow, types::Json};
use time::{OffsetDateTime, PrimitiveDateTime};

use super::{Event, MAX_NOTE, Progress, Report, append};
use crate::{
    audit::{self, Actor, Change},
    paging,
    scope::DataScope,
};

#[derive(Debug, thiserror::Error)]
pub(crate) enum Error {
    #[error("{0}")]
    Input(&'static str),
    #[error("当前记录状态不允许此操作，请刷新后重试")]
    Conflict,
    #[error(transparent)]
    Storage(#[from] sqlx::Error),
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct Dispatch {
    pub assigned_to: u64,
    note: Option<String>,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct Resolution {
    pub status: String,
    note: Option<String>,
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Locked {
    #[serde(rename = "ID")]
    id: u64,
    #[serde(rename = "DeviceID")]
    device: String,
    status: String,
    assigned_to: Option<u64>,
}

struct Transition<'a> {
    kind: &'a str,
    target: &'a str,
    assignee: u64,
    note: Option<&'a str>,
    after: Value,
}

#[derive(Serialize)]
pub(crate) struct ReportRow {
    #[serde(flatten)]
    report: Report,
    user_id: Option<String>,
    report_source: String,
    assigned_to: Option<String>,
    images: Value,
    #[serde(with = "time::serde::rfc3339")]
    updated_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    deleted_at: Option<OffsetDateTime>,
}

#[derive(Serialize)]
pub(crate) struct EventRow {
    #[serde(flatten)]
    progress: Progress,
    event_id: String,
    actor_id: Option<String>,
    assigned_to: Option<String>,
    user_visible: bool,
}

pub(crate) async fn list(
    db: &MySqlPool,
    actor: u64,
    page: &paging::Page,
    status: &str,
) -> Result<(Vec<ReportRow>, i64), sqlx::Error> {
    let scope = DataScope::read(db, actor).await?;
    let mut count = QueryBuilder::<MySql>::new("SELECT COUNT(*)");
    reports(&mut count, &scope, status);
    let total: i64 = count.build_query_scalar().fetch_one(db).await?;
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT f.id, f.device_id, f.user_id, CAST(f.report_source AS CHAR) AS report_source,
         CAST(f.fault_type AS CHAR) AS fault_type, f.description, f.images_json, CAST(f.status AS CHAR) AS status,
         f.assigned_to, f.resolved_at, f.created_at, f.updated_at, f.deleted_at",
    );
    reports(&mut query, &scope, status);
    query
        .push(" ORDER BY f.id DESC LIMIT ")
        .push_bind(page.size)
        .push(" OFFSET ")
        .push_bind(page.offset());
    let items = query.build().try_map(read_report).fetch_all(db).await?;
    Ok((items, total))
}

pub(crate) async fn history(
    db: &MySqlPool,
    actor: u64,
    report: u64,
    page: &paging::Page,
) -> Result<(Vec<EventRow>, i64), sqlx::Error> {
    let scope = DataScope::read(db, actor).await?;
    let mut query = QueryBuilder::<MySql>::new("SELECT f.id");
    reports(&mut query, &scope, "");
    query.push(" AND f.id = ").push_bind(report);
    query.build_query_scalar::<u64>().fetch_one(db).await?;
    let total: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM device_fault_report_event WHERE report_id = ?")
            .bind(report)
            .fetch_one(db)
            .await?;
    let items = sqlx::query(
        "SELECT id AS event_id, actor_id, assigned_to, CAST(event_type AS CHAR) AS event_type,
         from_status, to_status, note, created_at, user_visible FROM device_fault_report_event
         WHERE report_id = ? ORDER BY id DESC LIMIT ? OFFSET ?",
    )
    .bind(report)
    .bind(page.size)
    .bind(page.offset())
    .try_map(read_event)
    .fetch_all(db)
    .await?;
    Ok((items, total))
}

fn reports(query: &mut QueryBuilder<MySql>, scope: &DataScope, status: &str) {
    query.push(" FROM device_fault_report f");
    if !scope.unrestricted {
        query.push(" JOIN device_meta d ON d.device_id = f.device_id AND d.deleted_at IS NULL");
    }
    query.push(" WHERE f.deleted_at IS NULL");
    scope.stations(query, "d.station_id");
    scope.vendors(query, "d.vendor_id");
    if !status.is_empty() {
        query.push(" AND f.status = ").push_bind(status);
    }
}

impl Dispatch {
    pub(crate) async fn apply(
        &self,
        db: &MySqlPool,
        actor: &Actor<'_>,
        report: u64,
        request: &str,
    ) -> Result<(), Error> {
        if self.assigned_to == 0 || !note_length(self.note.as_deref()) {
            return Err(Error::Input("请指定有效人员，备注最多 2000 字"));
        }
        let mut tx = begin_read_committed(db).await?;
        let row = locked(&mut tx, actor.id, report).await?;
        let assignee = self.assigned_to;
        let eligible: bool = sqlx::query_scalar(
            "SELECT EXISTS (SELECT 1 FROM admin_user a
             JOIN role r ON r.id = a.role_id AND r.deleted_at IS NULL
             JOIN role_permission rp ON rp.role_id = r.id JOIN permission p ON p.id = rp.permission_id
             WHERE a.id = ? AND a.deleted_at IS NULL AND a.status = 'active' AND p.code = 'fault.resolve')",
        ).bind(assignee).fetch_one(&mut *tx).await?;
        if !eligible {
            return Err(Error::Input("指派账号不存在、未启用或无故障处理权限"));
        }
        let scope = DataScope::read(&mut *tx, assignee).await?;
        if !can_access(&mut tx, &scope, &row.device).await? {
            return Err(Error::Input("指派账号不在该设备数据范围内"));
        }
        if !matches!(row.status.as_str(), "open" | "dispatched") {
            return Err(Error::Conflict);
        }
        if row.assigned_to == Some(assignee) {
            tx.commit().await?;
            return Ok(());
        }
        let kind = if row.assigned_to.is_some() {
            "reassigned"
        } else {
            "dispatched"
        };
        sqlx::query(
            "UPDATE device_fault_report SET status = 'dispatched', assigned_to = ? WHERE id = ?",
        )
        .bind(assignee)
        .bind(report)
        .execute(&mut *tx)
        .await?;
        record(
            &mut tx,
            actor,
            request,
            &row,
            Transition {
                kind,
                target: "dispatched",
                assignee,
                note: self.note.as_deref(),
                after: json!(self),
            },
        )
        .await?;
        tx.commit().await?;
        Ok(())
    }
}

impl Resolution {
    pub(crate) async fn apply(
        &self,
        db: &MySqlPool,
        actor: &Actor<'_>,
        report: u64,
        request: &str,
    ) -> Result<(), Error> {
        let target = self.status.as_str();
        if !matches!(target, "fixed" | "closed")
            || !note_length(self.note.as_deref())
            || (target == "fixed"
                && self
                    .note
                    .as_deref()
                    .is_none_or(|note| note.trim().is_empty()))
        {
            return Err(Error::Input("状态无效或缺少修复说明"));
        }
        let mut tx = begin_read_committed(db).await?;
        let row = locked(&mut tx, actor.id, report).await?;
        if row.assigned_to != Some(actor.id) {
            return Err(Error::Conflict);
        }
        if row.status == target {
            tx.commit().await?;
            return Ok(());
        }
        if !matches!(
            (row.status.as_str(), target),
            ("dispatched", "fixed") | ("fixed", "closed")
        ) {
            return Err(Error::Conflict);
        }
        sqlx::query("UPDATE device_fault_report SET status = ?, resolved_at = UTC_TIMESTAMP(3) WHERE id = ?")
            .bind(target).bind(report).execute(&mut *tx).await?;
        record(
            &mut tx,
            actor,
            request,
            &row,
            Transition {
                kind: target,
                target,
                assignee: actor.id,
                note: self.note.as_deref(),
                after: json!(self),
            },
        )
        .await?;
        tx.commit().await?;
        Ok(())
    }
}

async fn locked(
    tx: &mut Transaction<'_, MySql>,
    actor: u64,
    report: u64,
) -> Result<Locked, sqlx::Error> {
    let scope = DataScope::read(&mut **tx, actor).await?;
    let (device, status, assigned_to) = sqlx::query_as(
        "SELECT device_id, CAST(status AS CHAR), assigned_to FROM device_fault_report
         WHERE id = ? AND deleted_at IS NULL FOR UPDATE",
    )
    .bind(report)
    .fetch_one(&mut **tx)
    .await?;
    let row = Locked {
        id: report,
        device,
        status,
        assigned_to,
    };
    if can_access(tx, &scope, &row.device).await? {
        Ok(row)
    } else {
        Err(sqlx::Error::RowNotFound)
    }
}

async fn can_access(
    tx: &mut Transaction<'_, MySql>,
    scope: &DataScope,
    device: &str,
) -> Result<bool, sqlx::Error> {
    if scope.unrestricted {
        return Ok(true);
    }
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT EXISTS (SELECT 1 FROM device_meta d WHERE d.deleted_at IS NULL AND d.device_id = ",
    );
    query.push_bind(device);
    scope.stations(&mut query, "d.station_id");
    scope.vendors(&mut query, "d.vendor_id");
    query.push(")");
    query.build_query_scalar().fetch_one(&mut **tx).await
}

async fn record(
    tx: &mut Transaction<'_, MySql>,
    actor: &Actor<'_>,
    request: &str,
    row: &Locked,
    change: Transition<'_>,
) -> Result<(), sqlx::Error> {
    append(
        tx,
        Event {
            report: row.id,
            kind: change.kind,
            previous: &row.status,
            next: change.target,
            actor: actor.id,
            assigned_to: Some(change.assignee),
            note: change.note,
            visible: true,
        },
    )
    .await?;
    audit::append(
        tx,
        actor,
        Change {
            module: "device_fault_report",
            action: change.kind,
            target_id: row.id,
            request_id: request,
            before: json!(row),
            after: change.after,
        },
    )
    .await
}

fn note_length(note: Option<&str>) -> bool {
    note.is_none_or(|value| value.chars().count() <= MAX_NOTE)
}

fn read_report(row: MySqlRow) -> Result<ReportRow, sqlx::Error> {
    let images = row
        .try_get::<Option<Json<Value>>, _>("images_json")?
        .map(|Json(value)| value);
    Ok(ReportRow {
        report: Report::read(&row)?,
        user_id: row
            .try_get::<Option<u64>, _>("user_id")?
            .map(|id| id.to_string()),
        report_source: row.try_get("report_source")?,
        assigned_to: row
            .try_get::<Option<u64>, _>("assigned_to")?
            .map(|id| id.to_string()),
        images: images
            .filter(|value| !value.is_null())
            .unwrap_or_else(|| json!([])),
        updated_at: row
            .try_get::<PrimitiveDateTime, _>("updated_at")?
            .assume_utc(),
        deleted_at: row
            .try_get::<Option<PrimitiveDateTime>, _>("deleted_at")?
            .map(PrimitiveDateTime::assume_utc),
    })
}

fn read_event(row: MySqlRow) -> Result<EventRow, sqlx::Error> {
    Ok(EventRow {
        progress: Progress::read(&row)?,
        event_id: row.try_get::<u64, _>("event_id")?.to_string(),
        actor_id: row
            .try_get::<Option<u64>, _>("actor_id")?
            .map(|id| id.to_string()),
        assigned_to: row
            .try_get::<Option<u64>, _>("assigned_to")?
            .map(|id| id.to_string()),
        user_visible: row.try_get("user_visible")?,
    })
}
