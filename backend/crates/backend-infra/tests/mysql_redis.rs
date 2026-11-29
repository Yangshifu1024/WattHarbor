//! 用真实 MySQL 8.4 和 Redis 8 验证连接契约。需通过环境变量指定测试服务。

use std::{env, path::Path, time::Duration};

use backend_infra::{
    mysql::{self, Isolation, PoolLimits},
    redis_stream,
};
use serde_json::{Value, json};
use sqlx::{
    Row,
    types::{BigDecimal, Json},
};
use time::{Date, Month};
use tokio::time::{sleep, timeout};

/// 使用单条连接验证会话，并让每个测试池保持独立。
fn limits() -> PoolLimits {
    PoolLimits {
        max_connections: 1,
        ..PoolLimits::default()
    }
}

#[tokio::test]
#[ignore = "需要 TEST_MYSQL_URL 和 TEST_MYSQL_CA 指定真实 MySQL"]
async fn mysql_verifies_tls_and_preserves_database_types() {
    let url = env::var("TEST_MYSQL_URL").expect("缺少 TEST_MYSQL_URL");
    let ca_path = env::var_os("TEST_MYSQL_CA").expect("缺少 TEST_MYSQL_CA");
    let ca = Path::new(&ca_path);
    let committed = mysql::connect(&url, ca, limits(), Isolation::ReadCommitted)
        .await
        .unwrap();
    let repeatable = mysql::connect(&url, ca, limits(), Isolation::RepeatableRead)
        .await
        .unwrap();
    for (pool, level) in [
        (&committed, "READ-COMMITTED"),
        (&repeatable, "REPEATABLE-READ"),
    ] {
        mysql::ping(pool).await.unwrap();
        let (zone, isolation): (String, String) =
            sqlx::query_as("SELECT @@session.time_zone, @@session.transaction_isolation")
                .fetch_one(pool)
                .await
                .unwrap();
        assert_eq!((zone.as_str(), isolation.as_str()), ("+00:00", level));
        let row = sqlx::query("SHOW SESSION STATUS LIKE 'Ssl_cipher'")
            .fetch_one(pool)
            .await
            .unwrap();
        assert!(!row.get::<String, _>(1).is_empty());
    }

    let mut connection = committed.acquire().await.unwrap();
    sqlx::query("CREATE TEMPORARY TABLE rust_connection_probe (id BIGINT UNSIGNED PRIMARY KEY, price DECIMAL(12,6), at DATETIME(3), details JSON, note VARCHAR(32) NULL)")
        .execute(&mut *connection).await.unwrap();
    let instant = Date::from_calendar_date(2026, Month::November, 28)
        .unwrap()
        .with_hms_milli(13, 30, 17, 321)
        .unwrap();
    let decimal: BigDecimal = "0.123456".parse().unwrap();
    let payload = json!({"event_id": "18446744073709551615", "ports": [1, 2], "amount": 0});
    let inserted = sqlx::query("INSERT INTO rust_connection_probe VALUES (?, ?, ?, ?, ?)")
        .bind(u64::MAX)
        .bind(&decimal)
        .bind(instant)
        .bind(Json(&payload))
        .bind(None::<String>)
        .execute(&mut *connection)
        .await
        .unwrap();
    assert_eq!(inserted.rows_affected(), 1);
    let row =
        sqlx::query("SELECT id, price, at, details, note FROM rust_connection_probe WHERE id = ?")
            .bind(u64::MAX)
            .fetch_one(&mut *connection)
            .await
            .unwrap();
    assert_eq!(row.get::<u64, _>("id"), u64::MAX);
    assert_eq!(row.get::<BigDecimal, _>("price"), decimal);
    assert_eq!(row.get::<time::PrimitiveDateTime, _>("at"), instant);
    assert_eq!(row.get::<Json<Value>, _>("details").0, payload);
    assert_eq!(row.get::<Option<String>, _>("note"), None);
    let updated = sqlx::query("UPDATE rust_connection_probe SET note = 'changed' WHERE id = ?")
        .bind(u64::MAX)
        .execute(&mut *connection)
        .await
        .unwrap();
    assert_eq!(updated.rows_affected(), 1);
    let unchanged = sqlx::query("UPDATE rust_connection_probe SET note = 'changed' WHERE id = ?")
        .bind(u64::MAX)
        .execute(&mut *connection)
        .await
        .unwrap();
    assert_eq!(unchanged.rows_affected(), 0);
    let missing = sqlx::query("UPDATE rust_connection_probe SET note = 'missing' WHERE id = ?")
        .bind(0_u64)
        .execute(&mut *connection)
        .await
        .unwrap();
    assert_eq!(missing.rows_affected(), 0);
}

#[tokio::test]
#[ignore = "需要真实 MySQL、正确 CA、错误主机的 URL 和错误 CA 文件"]
async fn mysql_rejects_wrong_identity_and_ca() {
    let url = env::var("TEST_MYSQL_URL").expect("缺少 TEST_MYSQL_URL");
    let wrong_host = env::var("TEST_MYSQL_WRONG_HOST_URL").expect("缺少 TEST_MYSQL_WRONG_HOST_URL");
    let ca = env::var_os("TEST_MYSQL_CA").expect("缺少 TEST_MYSQL_CA");
    let wrong_ca = env::var_os("TEST_MYSQL_WRONG_CA").expect("缺少 TEST_MYSQL_WRONG_CA");
    // 先验证正确配置连通，避免把测试服务离线误判为证书拒绝。
    mysql::connect(&url, Path::new(&ca), limits(), Isolation::RepeatableRead)
        .await
        .unwrap()
        .close()
        .await;
    for (endpoint, ca) in [(&wrong_host, &ca), (&url, &wrong_ca)] {
        let error = mysql::connect(endpoint, Path::new(ca), limits(), Isolation::RepeatableRead)
            .await
            .unwrap_err();
        let detail = format!("{error:#}");
        assert!(
            detail.contains("TLS") || detail.contains("certificate"),
            "{detail}"
        );
    }
}

#[tokio::test]
#[ignore = "需要 TEST_REDIS_URL 指向允许执行 CLIENT KILL 的测试 Redis"]
async fn redis_recovers_from_closed_connection_and_reads_stream() {
    let url = env::var("TEST_REDIS_URL").expect("缺少 TEST_REDIS_URL");
    let mut connection = redis_stream::connect(&url).await.unwrap();
    let mut control = redis_stream::connect(&url).await.unwrap();
    let before: u64 = redis::cmd("CLIENT")
        .arg("ID")
        .query_async(&mut connection)
        .await
        .unwrap();
    let killed: u64 = redis::cmd("CLIENT")
        .arg("KILL")
        .arg("ID")
        .arg(before)
        .query_async(&mut control)
        .await
        .unwrap();
    assert_eq!(killed, 1);
    let after = timeout(Duration::from_secs(8), async {
        loop {
            if let Ok(id) = redis::cmd("CLIENT")
                .arg("ID")
                .query_async::<u64>(&mut connection)
                .await
            {
                break id;
            }
            sleep(Duration::from_millis(50)).await;
        }
    })
    .await
    .unwrap();
    assert_ne!(before, after);
    redis_stream::ping(&connection).await.unwrap();
    // 在 Lua 单次执行内创建、读回并清理测试 Stream，不留下跨测试的键。
    let read: String = redis::Script::new("local id = redis.call('XADD', KEYS[1], '*', 'event_id', ARGV[1]); local events = redis.call('XRANGE', KEYS[1], id, id); redis.call('DEL', KEYS[1]); return events[1][2][2]")
        .key(format!("wattharbor:rust-connection-probe:{after}"))
        .arg("gateway-event-fixture")
        .invoke_async(&mut connection).await.unwrap();
    assert_eq!(read, "gateway-event-fixture");
}
