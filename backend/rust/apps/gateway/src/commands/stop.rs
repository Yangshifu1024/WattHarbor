//! 用户停机授权、命令持久化及到期重发。

use std::time::Duration;

use protocol_dc589::{Frame, platform};
use serde::{Deserialize, Serialize};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row};
use tokio::time::{MissedTickBehavior, interval};
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use crate::{central::Client, device::Registry};

use super::{CommandError, start::from_hex};

const STOP_FIELDS: &str = "SELECT s.command_id, s.device_id, s.port_no, s.user_id, \
    CAST(s.status AS CHAR) AS status, s.session_id FROM charge_stop_command s";

/// Central 停机授权绑定原用户、订单、设备、端口及已确认的启动命令。
#[derive(Default, Deserialize)]
#[serde(default)]
struct AuthorizedStop {
    charge_order_id: u64,
    order_no: String,
    user_id: u64,
    device_id: String,
    port_no: u8,
    port_id: u64,
    start_command_id: String,
}

#[derive(Serialize)]
pub struct StopReply {
    accepted: bool,
    stopped: bool,
    command_id: String,
    status: String,
}

struct StopJob {
    command_id: String,
    board: String,
    status: String,
    frame: Frame,
}

/// 保存或复用停机命令。只有首次受理需要重新调用 Central。
pub async fn request(
    pool: &MySqlPool,
    registry: &Registry,
    central: &Client,
    order: &str,
    user: u64,
) -> Result<StopReply, CommandError> {
    let (device, active) = if let Some(existing) = lookup(pool, order, user).await? {
        (existing.board, None)
    } else {
        let active = central
            .authorization::<AuthorizedStop>(order, "stop-authorization", Some(user))
            .await?
            .filter(|active| {
                active.order_no == order
                    && active.user_id == user
                    && active.charge_order_id > 0
                    && !active.device_id.is_empty()
                    && active.port_no > 0
                    && active.port_id > 0
                    && !active.start_command_id.is_empty()
            })
            .ok_or(CommandError::Conflict)?;
        (active.device_id.clone(), Some(active))
    };
    let _operation = registry.operation(&device).await;
    let mut job = match lookup(pool, order, user).await? {
        Some(existing) => existing,
        None => reserve(pool, active.as_ref().ok_or(CommandError::Conflict)?).await?,
    };
    if job.board != device {
        return Err(CommandError::Conflict);
    }
    if job.status == "pending"
        && registry.connected(&job.board)
        && mark_sent(pool, &job.command_id).await?
    {
        job.status = "sent".to_owned();
        let _ = registry.send(&job.board, job.frame).await;
    }
    Ok(StopReply {
        accepted: true,
        stopped: false,
        command_id: job.command_id,
        status: job.status,
    })
}

async fn lookup(pool: &MySqlPool, order: &str, user: u64) -> Result<Option<StopJob>, CommandError> {
    let mut query = QueryBuilder::<MySql>::new(STOP_FIELDS);
    query
        .push(" WHERE s.order_no = ")
        .push_bind(order)
        .push(" LIMIT 1");
    query
        .build()
        .fetch_optional(pool)
        .await?
        .map(|row| decode_job(row, Some(user)))
        .transpose()
}

fn decode_job(row: sqlx::mysql::MySqlRow, user: Option<u64>) -> Result<StopJob, CommandError> {
    if let Some(want) = user
        && row.try_get::<u64, _>("user_id")? != want
    {
        return Err(CommandError::Conflict);
    }
    let session = from_hex(row.try_get("session_id")?)?;
    let frame = platform::stop_frame(session, row.try_get("port_no")?)
        .map_err(|_| CommandError::Conflict)?;
    Ok(StopJob {
        command_id: row.try_get("command_id")?,
        board: row.try_get("device_id")?,
        status: row.try_get("status")?,
        frame,
    })
}

async fn reserve(pool: &MySqlPool, active: &AuthorizedStop) -> Result<StopJob, CommandError> {
    let mut tx = pool.begin().await?;
    let start = sqlx::query_as::<_, (String, String, u8, Option<u64>, String)>(
        "SELECT command_id, device_id, port_no, port_id, CAST(status AS CHAR) FROM charge_command \
         WHERE charge_order_id = ? AND order_no = ? AND user_id = ? LIMIT 1 FOR UPDATE",
    )
    .bind(active.charge_order_id)
    .bind(&active.order_no)
    .bind(active.user_id)
    .fetch_optional(&mut *tx)
    .await?
    .ok_or(CommandError::Conflict)?;
    let mut query = QueryBuilder::<MySql>::new(STOP_FIELDS);
    query
        .push(" WHERE s.order_no = ")
        .push_bind(&active.order_no)
        .push(" LIMIT 1 FOR UPDATE");
    if let Some(row) = query.build().fetch_optional(&mut *tx).await? {
        let job = decode_job(row, Some(active.user_id))?;
        tx.commit().await?;
        return Ok(job);
    }
    let (command, board, port, port_id, status) = start;
    if status != "acked"
        || command != active.start_command_id
        || board != active.device_id
        || port != active.port_no
        || port_id != Some(active.port_id)
    {
        return Err(CommandError::Conflict);
    }
    sqlx::query_scalar::<_, u64>(
        "SELECT id FROM device_port WHERE id = ? AND device_id = ? AND port_no = ? \
         AND current_order_id = ? AND status = 'charging' FOR UPDATE",
    )
    .bind(active.port_id)
    .bind(&active.device_id)
    .bind(active.port_no)
    .bind(&active.order_no)
    .fetch_optional(&mut *tx)
    .await?
    .ok_or(CommandError::Conflict)?;
    let command_id = Uuid::new_v4().to_string();
    let mut session = [0; 6];
    getrandom::fill(&mut session)
        .map_err(|error| anyhow::anyhow!("生成停止会话号失败：{error}"))?;
    let frame =
        platform::stop_frame(session, active.port_no).map_err(|_| CommandError::Conflict)?;
    sqlx::query(
        "INSERT INTO charge_stop_command (command_id, start_command_id, charge_order_id, order_no, user_id, device_id, \
           port_no, port_id, status, session_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?)",
    ).bind(&command_id).bind(&active.start_command_id).bind(active.charge_order_id).bind(&active.order_no)
        .bind(active.user_id).bind(&active.device_id).bind(active.port_no).bind(active.port_id)
        .bind(hex::encode(session)).execute(&mut *tx).await?;
    tx.commit().await?;
    Ok(StopJob {
        command_id,
        board: active.device_id.clone(),
        status: "pending".to_owned(),
        frame,
    })
}

const ACTIVE_STOP_JOIN: &str = " JOIN charge_command c ON c.command_id = s.start_command_id \
    AND c.charge_order_id = s.charge_order_id AND c.order_no = s.order_no AND c.device_id = s.device_id AND c.port_no = s.port_no \
    JOIN device_port p ON p.id = s.port_id AND p.id = c.port_id AND p.device_id = s.device_id AND p.port_no = s.port_no \
    AND p.current_order_id = s.order_no";

const STOP_DUE: &str = "(s.status = 'pending' OR (s.status = 'sent' AND s.sent_at < TIMESTAMPADD(SECOND, -10, UTC_TIMESTAMP(3))))";

async fn mark_sent(pool: &MySqlPool, id: &str) -> Result<bool, sqlx::Error> {
    let mut query = QueryBuilder::<MySql>::new("UPDATE charge_stop_command s");
    query
        .push(ACTIVE_STOP_JOIN)
        .push(" SET s.status = 'sent', s.sent_at = UTC_TIMESTAMP(3) WHERE s.command_id = ")
        .push_bind(id)
        .push(" AND c.status = 'acked' AND p.status = 'charging' AND ")
        .push(STOP_DUE);
    Ok(query.build().execute(pool).await?.rows_affected() == 1)
}

/// 每五秒读取一批到期停止命令，先筛选在线设备和原订单占用。
pub async fn retry(
    pool: MySqlPool,
    registry: std::sync::Arc<Registry>,
    stop: CancellationToken,
) -> anyhow::Result<()> {
    let mut tick = interval(Duration::from_secs(5));
    tick.set_missed_tick_behavior(MissedTickBehavior::Skip);
    tick.tick().await;
    loop {
        tokio::select! {
            biased;
            _ = stop.cancelled() => return Ok(()),
            _ = tick.tick() => if let Err(error) = retry_batch(&pool, &registry, &stop).await {
                tracing::warn!(%error, "用户停机重试查询失败");
            },
        }
    }
}

async fn retry_batch(
    pool: &MySqlPool,
    registry: &Registry,
    stop: &CancellationToken,
) -> Result<(), CommandError> {
    let online = registry.online_devices();
    if online.is_empty() {
        return Ok(());
    }
    let mut query = QueryBuilder::<MySql>::new(STOP_FIELDS);
    query
        .push(ACTIVE_STOP_JOIN)
        .push(" WHERE c.status = 'acked' AND p.status = 'charging' AND ")
        .push(STOP_DUE)
        .push(" AND s.device_id IN (");
    let mut ids = query.separated(", ");
    for device in online {
        ids.push_bind(device);
    }
    query.push(") ORDER BY COALESCE(s.sent_at, s.created_at), s.command_id LIMIT 50");
    let rows = query.build().fetch_all(pool).await?;
    for row in rows {
        if stop.is_cancelled() {
            break;
        }
        let outcome = async {
            let job = decode_job(row, None)?;
            let _operation = registry.operation(&job.board).await;
            if registry.connected(&job.board) && mark_sent(pool, &job.command_id).await? {
                registry.send(&job.board, job.frame).await?;
            }
            Ok::<_, CommandError>(())
        }
        .await;
        if let Err(error) = outcome {
            tracing::warn!(%error, "用户停机重试失败");
        }
    }
    Ok(())
}
