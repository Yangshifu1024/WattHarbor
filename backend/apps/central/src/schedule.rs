//! 定时任务运行器只执行代码登记的处理器，沿用 Worker 的持久任务和租约。

mod plan;
mod repo;

use std::{collections::BTreeMap, sync::Arc, time::Duration};

use anyhow::{Context, Result, anyhow};
use axum::{
    Extension, Json, Router,
    extract::{
        Path, State,
        rejection::{JsonRejection, PathRejection},
    },
    http::StatusCode,
    middleware,
    response::Response,
    routing::{get, post},
};
use backend_infra::{
    diagnostics::Scanners,
    http::{RequestId, authenticate, bad_request, respond, token_digest},
};
use futures_util::future::BoxFuture;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sqlx::MySqlPool;
use time::OffsetDateTime;
use tokio::time::{Instant, MissedTickBehavior, interval, timeout};
use tokio_util::{sync::CancellationToken, task::TaskTracker};

type Handler = fn(CancellationToken) -> BoxFuture<'static, Result<u64>>;

#[derive(Clone)]
pub(crate) struct Scheduler {
    db: Option<MySqlPool>,
    handlers: Arc<BTreeMap<&'static str, Handler>>,
    stop: CancellationToken,
    services: TaskTracker,
}

impl Scheduler {
    pub(crate) fn new(
        db: Option<MySqlPool>,
        stop: CancellationToken,
        services: TaskTracker,
    ) -> Self {
        // 当前生产 Go 运行器同样无登记处理器。数据库配置不会自动注册处理器。
        Self {
            db,
            handlers: Arc::default(),
            stop,
            services,
        }
    }

    pub(crate) fn router(&self, token: &str) -> Router {
        Router::new()
            .route(
                "/api/v1/internal/scheduled-tasks/{task_code}/last-run",
                get(last_run),
            )
            .route(
                "/api/v1/internal/scheduled-tasks/{task_code}/trigger",
                post(trigger),
            )
            .route_layer(middleware::from_fn_with_state(
                token_digest(token),
                authenticate,
            ))
            .with_state(self.clone())
    }

    pub(crate) async fn run(self, scanners: Arc<Scanners>) -> Result<()> {
        let Some(db) = &self.db else { return Ok(()) };
        let mut poll = interval(Duration::from_secs(1));
        poll.set_missed_tick_behavior(MissedTickBehavior::Skip);
        let mut cleanup_after = Instant::now();
        // 保留 Go 的首轮等待、每秒扫描和清理完成后重新计时。
        poll.tick().await;
        loop {
            tokio::select! {
                biased;
                _=self.stop.cancelled()=>return Ok(()),
                _=poll.tick()=>{}
            }
            if Instant::now() >= cleanup_after {
                tokio::select! {
                    biased;
                    _=self.stop.cancelled()=>return Ok(()),
                    result=scanners.run("scheduled history cleanup",repo::cleanup(db))=>{
                        if let Err(error) = result {
                            tracing::warn!(%error,"无法清理定时任务历史");
                        }
                    }
                }
                cleanup_after = Instant::now() + Duration::from_secs(3600);
            }
            if let Err(error) = scanners.run("scheduled tasks", self.run_due(db)).await {
                tracing::warn!(%error,"本轮定时任务执行失败");
            }
        }
    }

    async fn run_due(&self, db: &MySqlPool) -> Result<()> {
        if self.handlers.is_empty() || self.stop.is_cancelled() {
            return Ok(());
        }
        let tasks = tokio::select! {
            biased;
            _=self.stop.cancelled()=>return Ok(()),
            result=repo::due(db,self.handlers.keys().copied(),OffsetDateTime::now_utc())=>result?,
        };
        let mut failures = Vec::new();
        for task in tasks {
            if self.stop.is_cancelled() {
                break;
            }
            if let Err(cause) = self
                .execute(db, &task, false, None, self.stop.child_token())
                .await
            {
                failures.push(format!("{}: {cause:#}", task.task_code));
            }
        }
        if failures.is_empty() {
            Ok(())
        } else {
            Err(anyhow!(failures.join("\n")))
        }
    }

    async fn execute(
        &self,
        db: &MySqlPool,
        task: &repo::Task,
        force: bool,
        reason: Option<&str>,
        cancel: CancellationToken,
    ) -> Result<bool> {
        let handler = *self
            .handlers
            .get(task.task_code.as_str())
            .context("定时任务处理器不可用")?;
        let claim = tokio::select! {
            biased;
            _=cancel.cancelled()=>return Ok(false),
            result=repo::claim(db,task.id,force,reason)=>result?,
        };
        let Some(claim) = claim else { return Ok(false) };
        let worker_stop = cancel.child_token();
        let deadline = Instant::now() + Duration::from_secs(30);
        let job_stop = worker_stop.clone();
        let mut job = tokio::spawn(async move { handler(job_stop).await });
        let outcome = tokio::select! {
            biased;
            result=&mut job=>result.context("定时任务处理器异常").and_then(|result|result),
            _=cancel.cancelled()=>Err(anyhow!("context canceled")),
            _=tokio::time::sleep_until(deadline)=>Err(anyhow!("context deadline exceeded")),
        };
        worker_stop.cancel();
        if !job.is_finished() {
            job.abort();
            let _ = job.await;
        }
        let (rows, error_msg) = match &outcome {
            Ok(rows) => (*rows, None),
            Err(cause) => {
                let mut msg = format!("{cause:#}");
                msg.truncate(msg.floor_char_boundary(512));
                (0, Some(msg))
            }
        };
        timeout(
            Duration::from_secs(5),
            repo::finish(db, claim, rows, error_msg.as_deref()),
        )
        .await
        .context("保存定时任务结果超时")??;
        outcome.map(|_| true)
    }

    async fn find(
        &self,
        path: Result<Path<String>, PathRejection>,
    ) -> Result<Option<repo::Task>, LookupError> {
        let Path(raw) = path.map_err(|_| LookupError::Invalid)?;
        let code = raw.trim();
        if code.is_empty() || code.len() > 64 {
            return Err(LookupError::Invalid);
        }
        if !self.handlers.contains_key(code) {
            return Ok(None);
        }
        let db = self.db.as_ref().ok_or(LookupError::Storage)?;
        repo::by_code(db, code).await.map_err(|cause| {
            tracing::warn!(%cause,"定时任务读取失败");
            LookupError::Storage
        })
    }
}

enum LookupError {
    Invalid,
    Storage,
}

fn unavailable(id: &RequestId, message: &str) -> Response {
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        message,
        Value::Null,
    )
}

fn not_found(id: &RequestId) -> Response {
    respond(
        id,
        StatusCode::NOT_FOUND,
        1004,
        "定时任务不存在",
        Value::Null,
    )
}

fn lookup_error(id: &RequestId, error: LookupError) -> Response {
    match error {
        LookupError::Invalid => bad_request(id, "task_code 无效", &[]),
        LookupError::Storage => unavailable(id, "定时任务暂时无法读取"),
    }
}

#[derive(Serialize)]
struct LastRun {
    task_code: String,
    enabled: bool,
    #[serde(with = "time::serde::rfc3339::option")]
    last_run_at: Option<OffsetDateTime>,
    last_run_status: Option<String>,
    last_run_duration_ms: Option<i64>,
    error_message: Option<String>,
    consecutive_fail_count: u32,
    #[serde(with = "time::serde::rfc3339::option")]
    next_run_at: Option<OffsetDateTime>,
}

async fn last_run(
    State(service): State<Scheduler>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
) -> Response {
    let task = match service.find(path).await {
        Ok(Some(task)) => task,
        Ok(None) => return not_found(&id),
        Err(error) => return lookup_error(&id, error),
    };
    let db = service.db.as_ref().expect("任务配置来自数据库");
    let last = match repo::last(db, &task.task_code).await {
        Ok(last) => last,
        Err(error) => {
            tracing::warn!(%error,"定时任务执行记录读取失败");
            return unavailable(&id, "执行记录暂时无法读取");
        }
    };
    let duration = last
        .as_ref()
        .and_then(|log| Some((log.finished_at? - log.started_at).whole_milliseconds()))
        .and_then(|duration| i64::try_from(duration).ok());
    let body = LastRun {
        task_code: task.task_code,
        enabled: task.enabled,
        last_run_at: last.as_ref().map(|log| log.started_at),
        last_run_status: last.as_ref().map(|log| log.status.clone()),
        last_run_duration_ms: duration,
        error_message: last.and_then(|log| log.error_msg),
        consecutive_fail_count: task.consecutive_fail_count,
        next_run_at: task.next_run_at,
    };
    respond(&id, StatusCode::OK, 0, "ok", body)
}

#[derive(Deserialize)]
struct Trigger {
    trigger_reason: Option<String>,
    force: Option<bool>,
}

async fn trigger(
    State(service): State<Scheduler>,
    Extension(id): Extension<RequestId>,
    path: Result<Path<String>, PathRejection>,
    input: Result<Json<Trigger>, JsonRejection>,
) -> Response {
    let task = match service.find(path).await {
        Ok(Some(task)) => task,
        Ok(None) => return not_found(&id),
        Err(error) => return lookup_error(&id, error),
    };
    let Ok(Json(Trigger {
        trigger_reason: Some(reason),
        force,
    })) = input
    else {
        return bad_request(&id, "trigger_reason 须为 1 至 256 字符", &[]);
    };
    if reason.len() > 256 || reason.trim().is_empty() {
        return bad_request(&id, "trigger_reason 须为 1 至 256 字符", &[]);
    }
    let force = force.unwrap_or_default();
    if !task.enabled && !force {
        return respond(&id, StatusCode::CONFLICT, 2010, "任务已暂停", Value::Null);
    }
    let cancel = service.stop.child_token();
    let _cancel = cancel.clone().drop_guard();
    let work = service.clone();
    let code = task.task_code.clone();
    let result = service
        .services
        .spawn(async move {
            let db = work.db.as_ref().expect("任务配置来自数据库");
            work.execute(db, &task, force, Some(reason.trim()), cancel)
                .await
        })
        .await
        .context("定时任务无法完成")
        .and_then(|result| result);
    match result {
        Ok(true) => respond(
            &id,
            StatusCode::OK,
            0,
            "ok",
            json!({"task_code":code,"status":"success"}),
        ),
        Ok(false) => respond(&id, StatusCode::CONFLICT, 2010, "任务正在执行", Value::Null),
        Err(error) => {
            tracing::warn!(%error,task=%code,"手动定时任务执行失败");
            unavailable(&id, "任务执行失败")
        }
    }
}

#[cfg(test)]
mod tests;
