use std::sync::atomic::{AtomicBool, Ordering};

use backend_infra::{
    http::trace,
    mysql::{self, Isolation, PoolLimits},
};
use futures_util::FutureExt;
use reqwest::Client;
use tokio::{net::TcpListener, sync::Notify};

use super::*;

const CODE: &str = "rust_scheduler_test";
static STARTED: Notify = Notify::const_new();
static FINISH: Notify = Notify::const_new();
static FAIL: AtomicBool = AtomicBool::new(false);

fn handler(_: CancellationToken) -> BoxFuture<'static, Result<u64>> {
    async {
        if FAIL.load(Ordering::Acquire) {
            anyhow::bail!("fixture failed")
        }
        STARTED.notify_one();
        FINISH.notified().await;
        Ok(17)
    }
    .boxed()
}

#[tokio::test]
#[ignore = "需要隔离 Worker MySQL 及其 CA"]
async fn mysql_leases_takeover_cancellation_retention_and_http() -> Result<()> {
    let db = mysql::connect(
        &std::env::var("TEST_WORKER_MYSQL_URL")?,
        std::path::Path::new(&std::env::var("MYSQL_CA_PATH")?),
        PoolLimits::default(),
        Isolation::ReadCommitted,
    )
    .await?;
    let delete_fixture = || async {
        sqlx::query("DELETE FROM task_execution_log WHERE task_code=?")
            .bind(CODE)
            .execute(&db)
            .await?;
        sqlx::query("DELETE FROM scheduled_task WHERE task_code=?")
            .bind(CODE)
            .execute(&db)
            .await?;
        Ok::<_, sqlx::Error>(())
    };
    delete_fixture().await?;
    let result = exercise(&db).await;
    delete_fixture().await?;
    result
}

async fn exercise(db: &MySqlPool) -> Result<()> {
    let task_id = sqlx::query(
        "INSERT INTO scheduled_task(task_code,name,cron_expr,next_run_at)
         VALUES (?,'fixture','@every 15s',UTC_TIMESTAMP(3)-INTERVAL 1 MINUTE)",
    )
    .bind(CODE)
    .execute(db)
    .await?
    .last_insert_id();
    for (state, rows, age) in [
        ("success", 0u64, 2),
        ("failed", 0, 31),
        ("partial", 0, 31),
        ("success", 1, 2),
        ("success", 0, 0),
        ("running", 0, 31),
    ] {
        sqlx::query(
            "INSERT INTO task_execution_log(task_code,started_at,finished_at,status,affected_rows,created_month)
             VALUES (?,UTC_TIMESTAMP(3)-INTERVAL ? DAY,
                 IF(?='running',NULL,UTC_TIMESTAMP(3)-INTERVAL ? DAY),?,?,DATE_FORMAT(UTC_DATE(),'%Y-%m-01'))"
        ).bind(CODE).bind(age).bind(state).bind(age).bind(state).bind(rows).execute(db).await?;
    }
    repo::cleanup(db).await?;
    let statuses: Vec<String> = sqlx::query_scalar(
        "SELECT CAST(status AS CHAR) FROM task_execution_log WHERE task_code=? ORDER BY id",
    )
    .bind(CODE)
    .fetch_all(db)
    .await?;
    assert_eq!(statuses, ["success", "success", "running"]);

    let stop = CancellationToken::new();
    let tracker = TaskTracker::new();
    let mut service = Scheduler::new(Some(db.clone()), stop.clone(), tracker.clone());
    Arc::get_mut(&mut service.handlers)
        .unwrap()
        .insert(CODE, handler);
    let other = service.clone();
    let runner = tokio::spawn({
        let db = db.clone();
        async move { other.run_due(&db).await }
    });
    timeout(Duration::from_secs(8), STARTED.notified()).await?;

    let listener = TcpListener::bind("127.0.0.1:0").await?;
    let addr = listener.local_addr()?;
    let app = service
        .router("fixture-token")
        .layer(middleware::from_fn(trace));
    let finish_http = CancellationToken::new();
    let http = tokio::spawn(
        axum::serve(listener, app)
            .with_graceful_shutdown(finish_http.clone().cancelled_owned())
            .into_future(),
    );
    let client = Client::new();
    let base = format!("http://{addr}/api/v1/internal/scheduled-tasks");
    let call = |suffix: &str| {
        client
            .get(format!("{base}/{suffix}"))
            .header("X-Service-Token", "fixture-token")
    };
    let trigger = |reason: Value| {
        client
            .post(format!("{base}/{CODE}/trigger"))
            .header("X-Service-Token", "fixture-token")
            .json(&reason)
    };
    assert_eq!(
        client
            .get(format!("{base}/{CODE}/last-run"))
            .send()
            .await?
            .status(),
        401
    );
    assert_eq!(call("unknown/last-run").send().await?.status(), 404);
    assert_eq!(call("%20/last-run").send().await?.status(), 400);
    assert_eq!(
        trigger(json!({"trigger_reason":" "}))
            .send()
            .await?
            .status(),
        400
    );
    let conflict = trigger(json!({"trigger_reason":"concurrent","force":true}))
        .send()
        .await?;
    assert_eq!(conflict.status(), 409);
    assert_eq!(conflict.json::<Value>().await?["code"], 2010);
    let running = call(&format!("{CODE}/last-run"))
        .send()
        .await?
        .json::<Value>()
        .await?;
    assert_eq!(running["data"]["last_run_status"], "running");
    assert!(running["data"]["last_run_duration_ms"].is_null());

    FINISH.notify_one();
    runner.await??;
    let run = call(&format!("{CODE}/last-run"))
        .send()
        .await?
        .json::<Value>()
        .await?;
    assert_eq!(run["data"]["last_run_status"], "success");
    assert!(run["data"]["last_run_duration_ms"].is_number());
    let stale: Option<String> = sqlx::query_scalar(
        "SELECT error_msg FROM task_execution_log WHERE task_code=? ORDER BY started_at LIMIT 1",
    )
    .bind(CODE)
    .fetch_one(db)
    .await?;
    assert_eq!(stale.as_deref(), Some("worker stopped before completion"));
    let scheduled = repo::by_code(db, CODE).await?.unwrap().next_run_at.unwrap();
    assert!(scheduled > OffsetDateTime::now_utc());

    FAIL.store(true, Ordering::Release);
    for _ in 0..5 {
        assert_eq!(
            trigger(json!({"trigger_reason":"intentional"}))
                .send()
                .await?
                .status(),
            503
        );
    }
    let paused = repo::by_code(db, CODE).await?.unwrap();
    assert!(!paused.enabled && paused.consecutive_fail_count == 5);
    assert_eq!(
        trigger(json!({"trigger_reason":"paused"}))
            .send()
            .await?
            .status(),
        409
    );

    FAIL.store(false, Ordering::Release);
    let cancelled = CancellationToken::new();
    let task = tokio::spawn({
        let service = service.clone();
        let db = db.clone();
        let cancelled = cancelled.clone();
        async move {
            service
                .execute(&db, &paused, true, Some("cancelled"), cancelled)
                .await
        }
    });
    timeout(Duration::from_secs(8), STARTED.notified()).await?;
    cancelled.cancel();
    assert!(task.await?.is_err());
    let state: (Option<String>, bool, u32) = sqlx::query_as(
        "SELECT lease_token,enabled,consecutive_fail_count FROM scheduled_task WHERE id=?",
    )
    .bind(task_id)
    .fetch_one(db)
    .await?;
    assert_eq!(state, (None, false, 6));
    assert_eq!(
        repo::last(db, CODE).await?.unwrap().error_msg.as_deref(),
        Some("context canceled")
    );

    // 检查旧执行者不能推进新租约或覆盖新执行者的计划。
    let old = repo::claim(db, task_id, true, Some("old")).await?.unwrap();
    sqlx::query(
        "UPDATE scheduled_task SET lease_until=UTC_TIMESTAMP(3)-INTERVAL 1 SECOND WHERE id=?",
    )
    .bind(task_id)
    .execute(db)
    .await?;
    let replacement = repo::claim(db, task_id, true, Some("new")).await?.unwrap();
    assert!(repo::finish(db, old, 99, None).await.is_err());
    repo::finish(db, replacement, 19, None).await?;
    assert!(!repo::by_code(db, CODE).await?.unwrap().enabled);
    finish_http.cancel();
    timeout(Duration::from_secs(8), http).await???;
    tracker.close();
    tracker.wait().await;
    stop.cancel();
    Ok(())
}
