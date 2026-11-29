//! 下载和到期清理共用导出任务行锁。

use std::{sync::Arc, time::Duration};

use axum::{
    Extension,
    extract::{Path, State, rejection::PathRejection},
    http::{HeaderMap, Method},
    response::Response,
};
use backend_infra::{diagnostics::Scanners, http::RequestId, mysql::begin_read_committed};
use sqlx::{MySql, MySqlPool, Transaction};
use time::OffsetDateTime;
use tokio::time::{MissedTickBehavior, interval};
use tokio_util::sync::CancellationToken;

use super::{
    Directory,
    artifact::{self, Opened},
    file_response,
    generate::{Error, reply_error, transaction},
    repo, source,
};
use crate::{
    admin::{
        Service, bad_request, failure,
        repo::{Profile, lock_management_profile},
        require_permission,
        resource::path_id,
    },
    scope::DataScope,
};

const PERMISSION: &str = "export.create";

pub(super) async fn download(
    State(service): State<Service>,
    Extension(directory): Extension<Directory>,
    Extension(id): Extension<RequestId>,
    headers: HeaderMap,
    method: Method,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let profile = match require_permission(&service, &headers, PERMISSION).await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let Some(target) = path_id(path) else {
        return bad_request(&id, "ID 必须为正整数");
    };
    let stop = CancellationToken::new();
    let _cancelled = stop.clone().drop_guard();
    match open(&service.db, &profile, directory, target, stop).await {
        Ok(file) => file_response::serve(file, &headers, method == Method::HEAD),
        Err(cause) => reply_error(&id, cause),
    }
}

async fn open(
    db: &MySqlPool,
    profile: &Profile,
    directory: Directory,
    id: u64,
    stop: CancellationToken,
) -> Result<Opened, Error> {
    let mut tx = transaction(db).await?;
    let current = lock_management_profile(&mut tx, profile, PERMISSION).await?;
    let row = repo::by_id(&mut *tx, id, true).await?;
    if row.requested_by != current.id && !current.permits("admin_user.read") {
        return Err(Error::Forbidden("只能下载自己创建的导出文件"));
    }
    let resource = source::resource(&row.resource)
        .filter(|resource| current.permits(resource.permission))
        .ok_or(Error::Forbidden("没有下载该导出的权限"))?;
    let scope = DataScope::lock(&mut tx, current.id).await?;
    if resource.name == "bills" && !scope.unrestricted {
        return Err(Error::Forbidden("当前数据范围无权下载该财务导出"));
    }
    if row.status == "expired" {
        return Err(Error::Expired);
    }
    if row.status != "completed" || row.file_path.is_none() {
        return Err(Error::State("导出尚未完成"));
    }
    if expired(&row) {
        expire(&mut tx, &directory, &row).await?;
        tx.commit().await?;
        return Err(Error::Expired);
    }
    let mask = repo::mask(&mut tx, current.role_id, resource.table).await?;
    let copy = directory.clone();
    let (file, row) = tokio::task::spawn_blocking(move || {
        let file = artifact::verified(&copy, &row, resource, &scope, &mask, &stop)?;
        Ok::<_, Error>((file, row))
    })
    .await
    .map_err(|cause| Error::Io(cause.into()))??;
    if expired(&row) {
        drop(file);
        expire(&mut tx, &directory, &row).await?;
        tx.commit().await?;
        return Err(Error::Expired);
    }
    tx.commit().await?;
    Ok(file)
}

fn expired(row: &repo::Task) -> bool {
    row.expires_at
        .is_some_and(|until| OffsetDateTime::now_utc() >= until)
}

async fn expire(
    tx: &mut Transaction<'_, MySql>,
    directory: &Directory,
    row: &repo::Task,
) -> Result<(), Error> {
    tokio::task::block_in_place(|| artifact::remove(directory, row)).map_err(Error::Io)?;
    sqlx::query("UPDATE export_task SET status='expired' WHERE id=?")
        .bind(row.id)
        .execute(&mut **tx)
        .await?;
    Ok(())
}

pub(crate) async fn run_cleanup(
    db: MySqlPool,
    directory: Directory,
    scanners: Arc<Scanners>,
    stop: CancellationToken,
) -> anyhow::Result<()> {
    let mut timer = interval(Duration::from_secs(3600));
    timer.set_missed_tick_behavior(MissedTickBehavior::Skip);
    loop {
        tokio::select! {
            biased;
            _=stop.cancelled()=>return Ok(()),
            _=timer.tick()=>{}
        }
        tokio::select! {
            biased;
            _=stop.cancelled()=>return Ok(()),
            result=scanners.run("export cleanup", cleanup(&db,&directory))=>{
                if let Err(error)=result {
                    match error {
                        Error::Storage(error)=>tracing::warn!(%error,"导出清理查询失败"),
                        Error::Io(error)=>tracing::warn!(%error,"到期导出文件未清理"),
                        _=>tracing::warn!("导出清理未完成"),
                    }
                }
            }
        }
    }
}

async fn cleanup(db: &MySqlPool, directory: &Directory) -> Result<(), Error> {
    let ids:Vec<u64>=sqlx::query_scalar(
        "SELECT id FROM export_task WHERE status IN ('completed','failed') AND expires_at<=UTC_TIMESTAMP(3)
         ORDER BY id LIMIT 1000",
    ).fetch_all(db).await?;
    for id in ids {
        let mut tx = begin_read_committed(db).await?;
        let row = match repo::by_id(&mut *tx, id, true).await {
            Ok(row) => row,
            Err(sqlx::Error::RowNotFound) => continue,
            Err(cause) => return Err(cause.into()),
        };
        if matches!(row.status.as_str(), "completed" | "failed") && expired(&row) {
            expire(&mut tx, directory, &row).await?;
            tx.commit().await?;
        }
    }
    Ok(())
}
