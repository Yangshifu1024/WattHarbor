//! 后台运行诊断汇总本地任务以及 Gateway 队列。

use std::{net::SocketAddr, time::Duration};

use axum::{
    Extension,
    extract::{ConnectInfo, State},
    http::{HeaderMap, StatusCode},
    response::Response,
};
use backend_infra::{
    diagnostics::{Scanners, Snapshot, queue},
    http::{RequestId, respond},
    mysql::begin_read_committed,
    service_client::Client,
};
use reqwest::Method;
use serde_json::Value;
use sqlx::MySqlPool;
use tokio::time::{Instant, timeout_at};

use super::{Service, client_ip, failure, require_permission};
use crate::audit::{self, Actor, Change};

pub(super) async fn read(
    State(service): State<Service>,
    Extension(id): Extension<RequestId>,
    ConnectInfo(peer): ConnectInfo<SocketAddr>,
    headers: HeaderMap,
) -> Response {
    let profile = match require_permission(&service, &headers, "audit.read").await {
        Ok(profile) => profile,
        Err(cause) => return failure(&id, cause),
    };
    let deadline = Instant::now() + Duration::from_secs(2);
    let ip = client_ip(peer, &headers, &service.trusted).to_string();
    let audit = timeout_at(deadline, async {
        let mut tx = begin_read_committed(&service.db).await?;
        audit::append(
            &mut tx,
            &Actor {
                id: profile.id,
                username: &profile.username,
                client_ip: &ip,
            },
            Change {
                module: "diagnostics",
                action: "read",
                target_id: 0,
                request_id: id.as_str(),
                before: Value::Null,
                after: Value::Null,
            },
        )
        .await?;
        tx.commit().await
    })
    .await;
    match audit {
        Ok(Ok(())) => {}
        Ok(Err(cause)) => {
            tracing::warn!(%cause,"运行诊断审计未保存");
            return audit_unavailable(&id);
        }
        Err(_) => return audit_unavailable(&id),
    }
    let (mut current, gateway) = tokio::join!(
        local(&service.db, &service.scanners, deadline),
        fetch_gateway(service.gateway.as_ref(), deadline),
    );
    current.scanners = std::mem::take(&mut current.scanners)
        .into_iter()
        .map(|(name, value)| (format!("worker.{name}"), value))
        .collect();
    if let Some(remote) = gateway {
        current.scanners.extend(
            remote
                .scanners
                .into_iter()
                .map(|(name, entry)| (format!("gateway.{name}"), entry)),
        );
        current.queues.extend(remote.queues);
        current.unavailable.extend(remote.unavailable);
    } else {
        current.unavailable.push("gateway".into());
    }
    respond(&id, StatusCode::OK, 0, "ok", current)
}

pub(crate) async fn local(pool: &MySqlPool, scanners: &Scanners, deadline: Instant) -> Snapshot {
    let (pending, failed, billing, charging, exports) = tokio::join!(
        queue(
            pool,
            "SELECT COUNT(*), MIN(created_at) FROM event_outbox WHERE status='pending'",
            deadline
        ),
        queue(
            pool,
            "SELECT COUNT(*), MIN(created_at) FROM event_outbox WHERE status='failed'",
            deadline
        ),
        queue(
            pool,
            "SELECT COUNT(*), MIN(next_attempt_at) FROM charge_billing_job WHERE status='pending'",
            deadline
        ),
        queue(
            pool,
            "SELECT COUNT(*), MIN(started_at) FROM charge_order WHERE deleted_at IS NULL
             AND business_status='charging' AND started_at<UTC_TIMESTAMP(3)-INTERVAL 2 HOUR",
            deadline
        ),
        queue(
            pool,
            "SELECT COUNT(*), MIN(created_at) FROM export_task WHERE status='running'",
            deadline
        ),
    );
    let mut current = Snapshot {
        scanners: scanners.snapshot(),
        ..Default::default()
    };
    for (name, depth) in [
        ("domain_events_pending", pending),
        ("domain_events_failed", failed),
        ("billing_pending", billing),
        ("charging_over_2h", charging),
        ("exports_processing", exports),
    ] {
        current.record_queue(name, depth);
    }
    current
}

async fn fetch_gateway(gateway: Option<&Client>, deadline: Instant) -> Option<Snapshot> {
    let gateway = gateway?;
    timeout_at(deadline, async {
        let request = gateway.request(Method::GET, &["api", "v1", "internal", "diagnostics"]);
        Client::bounded_json(Client::send(request).await?, StatusCode::OK, 256 << 10).await
    })
    .await
    .ok()?
    .ok()
}

fn audit_unavailable(id: &RequestId) -> Response {
    respond(
        id,
        StatusCode::SERVICE_UNAVAILABLE,
        5003,
        "数据暂时无法读取或保存，请稍后重试",
        Value::Null,
    )
}

#[cfg(test)]
mod tests {
    use super::local;
    use backend_infra::diagnostics::Scanners;
    use std::time::Duration;
    use tokio::time::Instant;

    /// 验证诊断指标 charging_over_2h 按 business_status='charging' 且开始超过 2 小时计数。
    /// 使用单连接会话临时表，测试连接关闭后自动释放，不污染基础表。
    #[tokio::test]
    #[ignore = "需要隔离 Central MySQL"]
    async fn local_counts_charging_over_2h_by_business_status() -> anyhow::Result<()> {
        let db = crate::test_db::single_connection().await?;
        sqlx::query(
            "CREATE TEMPORARY TABLE charge_order AS SELECT * FROM central_db.charge_order LIMIT 0",
        )
        .execute(&db)
        .await?;
        sqlx::query(
            "INSERT INTO charge_order (id, order_no, user_id, device_id, port_no, business_status, payment_status, started_at, created_month, created_at, updated_at, deleted_at, discount_cents) VALUES \
             (1, 'C-DIAG-1', 1001, 'DEV01', 1, 'charging', 'paid', UTC_TIMESTAMP(3) - INTERVAL 3 HOUR, '2026-12-01', UTC_TIMESTAMP(3), UTC_TIMESTAMP(3), NULL, 0), \
             (2, 'C-DIAG-2', 1001, 'DEV01', 2, 'completed', 'paid', UTC_TIMESTAMP(3) - INTERVAL 3 HOUR, '2026-12-01', UTC_TIMESTAMP(3), UTC_TIMESTAMP(3), NULL, 0), \
             (3, 'C-DIAG-3', 1001, 'DEV01', 3, 'charging', 'paid', UTC_TIMESTAMP(3) - INTERVAL 1 HOUR, '2026-12-01', UTC_TIMESTAMP(3), UTC_TIMESTAMP(3), NULL, 0)",
        )
        .execute(&db)
        .await?;

        let snapshot = local(
            &db,
            &Scanners::default(),
            Instant::now() + Duration::from_secs(5),
        )
        .await;
        assert!(snapshot.unavailable.is_empty());
        let encoded = serde_json::to_value(&snapshot)?;
        assert_eq!(encoded["queues"]["charging_over_2h"]["count"], 1);
        Ok(())
    }
}
