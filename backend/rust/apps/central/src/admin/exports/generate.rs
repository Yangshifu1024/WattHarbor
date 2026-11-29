//! 同步受理导出，持有任务与授权锁直到文件和完成状态保存。

use std::net::SocketAddr;

use anyhow::Context;
use axum::{
    Extension,
    body::Bytes,
    extract::{ConnectInfo, State, rejection::BytesRejection},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::http::{RequestId, respond};
use serde::Deserialize;
use serde_json::{Map, Value, json};
use sqlx::{MySql, MySqlPool, Transaction, types::Json};
use time::{Duration, OffsetDateTime};
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use super::{
    Directory, MAX_ROWS, artifact, repo,
    source::{self, Resource},
};
use crate::{
    admin::{
        Service, bad_request, client_ip, failure,
        repo::{Profile, lock_management_profile},
        require_permission,
        resource::resource_input,
    },
    audit::{self, Actor, Change},
    scope::DataScope,
};

const PERMISSION: &str = "export.create";

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields)]
struct Input {
    request_id: String,
    resource: String,
    format: String,
    filter: Option<Map<String, Value>>,
}

impl Input {
    fn validate(&mut self) -> Result<(Uuid, &'static Resource), &'static str> {
        let request = Uuid::parse_str(&self.request_id)
            .ok()
            .filter(|_| self.request_id.len() == 36)
            .ok_or("请提供 UUID 格式的请求号")?;
        let resource = source::resource(&self.resource).ok_or("不支持的导出资源")?;
        if self.format.is_empty() {
            self.format = "csv".into();
        }
        if !matches!(self.format.as_str(), "csv" | "xlsx") {
            return Err("导出格式无效");
        }
        if resource.name == "bills" && source::period(self.filter.as_ref()).is_none() {
            return Err("账单导出需提供不超过 31 天的 from/to 日期");
        }
        Ok((request, resource))
    }
}

pub(super) enum Error {
    Storage(sqlx::Error),
    Auth(crate::admin::Error),
    Forbidden(&'static str),
    Conflict,
    State(&'static str),
    Expired,
    Failure(&'static str),
    Io(anyhow::Error),
}

impl From<sqlx::Error> for Error {
    fn from(cause: sqlx::Error) -> Self {
        Self::Storage(cause)
    }
}

impl From<crate::admin::Error> for Error {
    fn from(cause: crate::admin::Error) -> Self {
        match cause {
            crate::admin::Error::Database(cause) => Self::Storage(cause),
            crate::admin::Error::Permission => Self::Forbidden("没有导出该资源的权限"),
            cause => Self::Auth(cause),
        }
    }
}

impl Error {
    fn reason(&self) -> &'static str {
        match self {
            Self::Forbidden(message) | Self::Failure(message) => message,
            Self::Expired => "导出文件已过期，请重新导出",
            _ => "导出文件生成失败",
        }
    }
}

struct Work {
    profile: Profile,
    directory: Directory,
    client_ip: String,
    trace: String,
    stop: CancellationToken,
}

pub(super) async fn create(
    State(service): State<Service>,
    Extension(directory): Extension<Directory>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
    body: Result<Bytes, BytesRejection>,
) -> Response {
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let mut input: Input = match resource_input(body) {
        Ok(input) => input,
        Err(message) => return bad_request(&id, message),
    };
    let (request, resource) = match input.validate() {
        Ok(result) => result,
        Err(message) => return bad_request(&id, message),
    };
    let trace = headers
        .get("x-request-id")
        .and_then(|value| value.to_str().ok())
        .unwrap_or_default()
        .to_owned();
    let client_ip = client_ip(peer, &headers, &service.trusted).to_string();
    let number = format!("EXP{}", request.simple().to_string().to_ascii_uppercase());
    let stop = CancellationToken::new();
    let _cancelled = stop.clone().drop_guard();
    let work = Work {
        profile,
        directory,
        client_ip,
        trace,
        stop,
    };
    // 文件编码期间持锁。客户端提前离开时，独立跟踪的任务先停止文件写入再释放事务。
    let job = service
        .tasks
        .spawn(async move { work.run(&service.db, &number, input, resource).await });
    let result = job
        .await
        .map_err(|cause| Error::Io(cause.into()))
        .and_then(|result| result);
    match result {
        Ok(data) => respond(&id, StatusCode::OK, 0, "ok", data),
        Err(cause) => reply_error(&id, cause),
    }
}

pub(super) async fn transaction(
    db: &MySqlPool,
) -> Result<Transaction<'static, MySql>, sqlx::Error> {
    // 权限和范围表的共享锁须覆盖新的范围与脱敏规则插入。
    db.begin_with("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ; START TRANSACTION")
        .await
}

impl Work {
    async fn run(
        &self,
        db: &MySqlPool,
        number: &str,
        input: Input,
        resource: &Resource,
    ) -> Result<Value, Error> {
        let row = self.claim(db, number, input, resource).await?;
        if active(&row.status) {
            self.check_cancelled()?;
            let mut owned = false;
            let mut files = false;
            let result = self
                .generate(db, number, resource, &mut owned, &mut files)
                .await;
            if let Err(cause) = result {
                if !owned {
                    return Err(cause);
                }
                log_generation(&cause);
                let failed = tokio::time::timeout(
                    std::time::Duration::from_secs(5),
                    self.recover(db, number, cause.reason(), files),
                )
                .await
                .map_err(|cause| Error::Io(cause.into()))??;
                if failed {
                    return Ok(
                        json!({"task_no":number,"status":"failed","message":"导出失败，请稍后重试"}),
                    );
                }
            }
            return Ok(summary(repo::by_number(db, number, false).await?));
        }
        Ok(summary(row))
    }

    async fn claim(
        &self,
        db: &MySqlPool,
        number: &str,
        input: Input,
        resource: &Resource,
    ) -> Result<repo::Task, Error> {
        let mut tx = transaction(db).await?;
        let current = lock_management_profile(&mut tx, &self.profile, PERMISSION).await?;
        check_scope(&mut tx, &current, resource).await?;
        self.check_cancelled()?;
        let inserted=sqlx::query(
            "INSERT INTO export_task(task_no,resource,file_format,status,requested_by,filter_json,expires_at)
             VALUES (?,?,?,'pending',?,?,?) ON DUPLICATE KEY UPDATE task_no=task_no",
        )
        .bind(number).bind(resource.name).bind(&input.format).bind(current.id).bind(Json(&input.filter))
        .bind(OffsetDateTime::now_utc()+Duration::hours(24)).execute(&mut *tx).await?.rows_affected()==1;
        let row = repo::by_number(&mut *tx, number, true).await?;
        let filter = parse_filter(&row)?;
        if row.requested_by != current.id
            || row.resource != input.resource
            || row.file_format != input.format
            || !same_filter(&filter, &input.filter)
        {
            return Err(Error::Conflict);
        }
        if inserted {
            audit::append(
                &mut tx,
                &self.actor(&current),
                Change {
                    module: "export_task",
                    action: "create",
                    target_id: 0,
                    request_id: &self.trace,
                    before: Value::Null,
                    after: json!({"resource":resource.name,"task_no":number}),
                },
            )
            .await?;
        }
        self.check_cancelled()?;
        tx.commit().await?;
        Ok(row)
    }

    async fn generate(
        &self,
        db: &MySqlPool,
        number: &str,
        resource: &Resource,
        owned: &mut bool,
        files: &mut bool,
    ) -> Result<(), Error> {
        let mut tx = transaction(db).await?;
        let current = lock_management_profile(&mut tx, &self.profile, PERMISSION).await?;
        let row = repo::by_number(&mut *tx, number, true).await?;
        if row.requested_by != current.id {
            return Err(Error::Forbidden("只能生成自己创建的导出文件"));
        }
        *owned = true;
        if matches!(row.status.as_str(), "completed" | "failed" | "expired") {
            return Ok(());
        }
        if !active(&row.status) || row.resource != resource.name {
            return Err(Error::Conflict);
        }
        check_expiry(&row)?;
        let scope = check_scope(&mut tx, &current, resource).await?;
        let mask = repo::mask(&mut tx, current.role_id, resource.table).await?;
        let filter = parse_filter(&row)?;
        let dates = source::period(filter.as_ref());
        self.check_cancelled()?;
        let records = source::records(&mut tx, resource, &scope, dates, &mask).await?;
        if records.len() > MAX_ROWS {
            return Err(Error::Failure("导出超过 50000 行，请缩小范围"));
        }
        let count = records.len() as u32;
        let document =
            artifact::Document::new(&row, resource, &scope, &mask, records).map_err(Error::Io)?;
        let directory = self.directory.clone();
        let stop = self.stop.clone();
        let (result, file_exists) = tokio::task::spawn_blocking(move || {
            let result = document.write(&directory, &stop);
            (result, directory.path().is_dir())
        })
        .await
        .map_err(|cause| Error::Io(cause.into()))?;
        *files = file_exists;
        let path = result.map_err(Error::Io)?;
        let path = path
            .to_str()
            .context("导出路径不是 UTF-8")
            .map_err(Error::Io)?;
        self.check_cancelled()?;
        check_expiry(&row)?;
        let saved = sqlx::query("UPDATE export_task SET status='completed',row_count=?,file_path=?,completed_at=UTC_TIMESTAMP(3),error_msg=NULL
            WHERE id=? AND status IN ('pending','running')")
            .bind(count).bind(path).bind(row.id).execute(&mut *tx).await?;
        if saved.rows_affected() != 1 {
            return Err(Error::Conflict);
        }
        tx.commit().await?;
        Ok(())
    }

    async fn recover(
        &self,
        db: &MySqlPool,
        number: &str,
        reason: &str,
        files: bool,
    ) -> Result<bool, Error> {
        let mut tx = transaction(db).await?;
        let row = repo::by_number(&mut *tx, number, true).await?;
        if row.requested_by != self.profile.id {
            return Err(Error::Forbidden("只能生成自己创建的导出文件"));
        }
        if !active(&row.status) {
            return Ok(false);
        }
        // 避免超时后后台阻塞线程继续删文件。文件操作短且在本事务锁的生命周期内同步完成。
        let removal = tokio::task::block_in_place(|| artifact::remove(&self.directory, &row));
        if let Err(cause) = removal
            && files
        {
            return Err(Error::Io(cause));
        }
        let saved = sqlx::query(
            "UPDATE export_task SET status='failed',error_msg=?
            WHERE id=? AND status IN ('pending','running')",
        )
        .bind(reason)
        .bind(row.id)
        .execute(&mut *tx)
        .await?;
        if saved.rows_affected() != 1 {
            return Err(Error::Conflict);
        }
        tx.commit().await?;
        Ok(true)
    }

    fn check_cancelled(&self) -> Result<(), Error> {
        if self.stop.is_cancelled() {
            Err(Error::Failure("导出请求已取消"))
        } else {
            Ok(())
        }
    }

    fn actor<'a>(&'a self, profile: &'a Profile) -> Actor<'a> {
        Actor {
            id: profile.id,
            username: &profile.username,
            client_ip: &self.client_ip,
        }
    }
}

fn active(status: &str) -> bool {
    matches!(status, "pending" | "running")
}

fn summary(row: repo::Task) -> Value {
    let expiry = row.expires_at.and_then(|at| {
        at.format(&time::format_description::well_known::Rfc3339)
            .ok()
    });
    json!({"task_no":row.task_no,"status":row.status,"row_count":row.row_count,"expires_at":expiry})
}

fn parse_filter(row: &repo::Task) -> Result<Option<Map<String, Value>>, Error> {
    let Some(text) = row.filter_json.as_deref() else {
        return Ok(None);
    };
    serde_json::from_str(text)
        .context("历史导出筛选条件无效")
        .map_err(Error::Io)
}

fn same_filter(left: &Option<Map<String, Value>>, right: &Option<Map<String, Value>>) -> bool {
    fn equal(a: &Value, b: &Value) -> bool {
        match (a, b) {
            (Value::Number(a), Value::Number(b)) => a.as_f64() == b.as_f64(),
            (Value::Array(a), Value::Array(b)) => {
                a.len() == b.len() && a.iter().zip(b).all(|(a, b)| equal(a, b))
            }
            (Value::Object(a), Value::Object(b)) => maps(a, b),
            _ => a == b,
        }
    }
    fn maps(a: &Map<String, Value>, b: &Map<String, Value>) -> bool {
        a.len() == b.len()
            && a.iter()
                .all(|(key, value)| b.get(key).is_some_and(|other| equal(value, other)))
    }
    match (left, right) {
        (Some(a), Some(b)) => maps(a, b),
        (None, None) => true,
        _ => false,
    }
}

async fn check_scope(
    tx: &mut Transaction<'_, MySql>,
    profile: &Profile,
    resource: &Resource,
) -> Result<DataScope, Error> {
    if !profile.permits(resource.permission) {
        return Err(Error::Forbidden("没有导出该资源的权限"));
    }
    let scope = DataScope::lock(tx, profile.id).await?;
    if resource.name == "bills" && !scope.unrestricted {
        return Err(Error::Forbidden("该财务资源只允许全局数据范围导出"));
    }
    Ok(scope)
}

fn check_expiry(row: &repo::Task) -> Result<(), Error> {
    if row
        .expires_at
        .is_some_and(|expiry| OffsetDateTime::now_utc() >= expiry)
    {
        return Err(Error::Expired);
    }
    Ok(())
}

fn log_generation(cause: &Error) {
    match cause {
        Error::Storage(cause) => tracing::warn!(%cause,"导出任务写入失败"),
        Error::Io(cause) => tracing::warn!(%cause,"导出文件生成失败"),
        _ => tracing::warn!(reason = cause.reason(), "导出任务未完成"),
    }
}

pub(super) fn reply_error(id: &RequestId, cause: Error) -> Response {
    match cause {
        Error::Auth(cause) => failure(id, cause),
        Error::Forbidden(message) => respond(id, StatusCode::FORBIDDEN, 1003, message, Value::Null),
        Error::State(message) => respond(id, StatusCode::CONFLICT, 2009, message, Value::Null),
        Error::Conflict => respond(
            id,
            StatusCode::CONFLICT,
            2009,
            "当前记录状态不允许此操作，请刷新后重试",
            Value::Null,
        ),
        Error::Expired => respond(
            id,
            StatusCode::GONE,
            1007,
            "导出文件已过期，请重新导出",
            Value::Null,
        ),
        Error::Storage(sqlx::Error::RowNotFound) => respond(
            id,
            StatusCode::NOT_FOUND,
            1004,
            "记录不存在或已删除",
            Value::Null,
        ),
        cause => {
            log_generation(&cause);
            respond(
                id,
                StatusCode::SERVICE_UNAVAILABLE,
                5003,
                "数据暂时无法读取或保存，请稍后重试",
                Value::Null,
            )
        }
    }
}
