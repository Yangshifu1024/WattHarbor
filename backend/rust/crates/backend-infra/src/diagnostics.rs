//! 后台任务执行快照及有界积压查询。

use std::{collections::BTreeMap, future::Future, sync::Mutex};

use serde::{Deserialize, Serialize};
use sqlx::MySqlPool;
use time::{OffsetDateTime, PrimitiveDateTime};
use tokio::time::{Instant, timeout_at};

#[derive(Default)]
pub struct Scanners(Mutex<BTreeMap<String, TaskStatus>>);

#[derive(Clone, Copy, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum State {
    Running,
    Ok,
    Failed,
}

#[derive(Clone, Deserialize, Serialize)]
pub struct TaskStatus {
    #[serde(with = "time::serde::rfc3339")]
    started_at: OffsetDateTime,
    #[serde(with = "time::serde::rfc3339::option")]
    finished_at: Option<OffsetDateTime>,
    #[serde(with = "time::serde::rfc3339::option")]
    last_success: Option<OffsetDateTime>,
    duration_ms: u64,
    state: State,
}

impl Scanners {
    /// 记录本轮开始及结束，失败保留上次成功时刻。
    pub async fn run<T, E>(
        &self,
        name: &'static str,
        operation: impl Future<Output = Result<T, E>>,
    ) -> Result<T, E> {
        let start = Instant::now();
        {
            let mut tasks = self.0.lock().expect("扫描器状态锁未中毒");
            let previous = tasks.get(name);
            let pending = TaskStatus {
                started_at: OffsetDateTime::now_utc(),
                finished_at: None,
                last_success: previous.and_then(|task| task.last_success),
                duration_ms: previous.map_or(0, |task| task.duration_ms),
                state: State::Running,
            };
            tasks.insert(name.to_owned(), pending);
        }
        let result = operation.await;
        let mut tasks = self.0.lock().expect("扫描器状态锁未中毒");
        let status = tasks.get_mut(name).expect("已登记扫描器");
        let end = OffsetDateTime::now_utc();
        status.finished_at = Some(end);
        status.duration_ms = start.elapsed().as_millis().try_into().unwrap_or(u64::MAX);
        status.state = if result.is_ok() {
            status.last_success = Some(end);
            State::Ok
        } else {
            State::Failed
        };
        result
    }

    pub fn snapshot(&self) -> BTreeMap<String, TaskStatus> {
        self.0.lock().expect("扫描器状态锁未中毒").clone()
    }
}

#[derive(Default, Deserialize, Serialize)]
pub struct Snapshot {
    pub scanners: BTreeMap<String, TaskStatus>,
    pub queues: BTreeMap<String, QueueDepth>,
    pub unavailable: Vec<String>,
}

#[derive(Deserialize, Serialize)]
pub struct QueueDepth {
    count: i64,
    #[serde(with = "time::serde::rfc3339::option")]
    oldest_at: Option<OffsetDateTime>,
}

impl Snapshot {
    pub fn record_queue(&mut self, name: &str, depth: Option<QueueDepth>) {
        match depth {
            Some(depth) => {
                self.queues.insert(name.to_owned(), depth);
            }
            None => self.unavailable.push(name.to_owned()),
        }
    }
}

/// 各表的聚合查询共用调用方的截止时间。
pub async fn queue(pool: &MySqlPool, sql: &'static str, deadline: Instant) -> Option<QueueDepth> {
    let (count, oldest_at): (i64, Option<PrimitiveDateTime>) =
        timeout_at(deadline, sqlx::query_as(sql).fetch_one(pool))
            .await
            .ok()?
            .ok()?;
    Some(QueueDepth {
        count,
        oldest_at: oldest_at.map(PrimitiveDateTime::assume_utc),
    })
}
