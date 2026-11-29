//! 启动补偿仅操作原订单占用，并复用已保存的停止会话。

use protocol_dc589::{Frame, platform};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row};
use tokio_util::sync::CancellationToken;

use crate::device::Registry;

use super::{
    CommandError,
    start::{START_ACK_OVERDUE, from_hex, mark_stop_sent},
};

struct Job {
    id: String,
    board: String,
    wire: Frame,
}

/// 中央拒绝启动后请求补偿，先提交撤回或停止状态，再发送补偿指令。
pub async fn request(
    pool: &MySqlPool,
    registry: &Registry,
    order: &str,
    id: &str,
) -> Result<(), CommandError> {
    let board = sqlx::query_scalar::<_, String>(
        "SELECT device_id FROM charge_command WHERE order_no = ? AND command_id = ? LIMIT 1",
    )
    .bind(order)
    .bind(id)
    .fetch_optional(pool)
    .await?
    .ok_or(CommandError::Conflict)?;
    let _operation = registry.operation(&board).await;
    if let Some(job) = reserve(pool, order, id).await? {
        if job.board != board {
            return Err(CommandError::Conflict);
        }
        send(pool, registry, job, true).await?;
    }
    Ok(())
}

/// 先锁命令，再锁定其绑定端口。端口已换单或完成时返回无操作。
async fn reserve(pool: &MySqlPool, order: &str, id: &str) -> Result<Option<Job>, CommandError> {
    let mut tx = pool.begin().await?;
    let row = sqlx::query("SELECT command_id, order_no, device_id, port_no, port_id, CAST(status AS CHAR) AS status, stop_session_id \
        FROM charge_command WHERE order_no = ? LIMIT 1 FOR UPDATE")
        .bind(order).fetch_optional(&mut *tx).await?.ok_or(CommandError::Conflict)?;
    let command_id: &str = row.try_get("command_id")?;
    let port_id: Option<u64> = row.try_get("port_id")?;
    let Some(port_id) = port_id.filter(|id| *id > 0) else {
        return Err(CommandError::Conflict);
    };
    if command_id != id {
        return Err(CommandError::Conflict);
    }
    let board: &str = row.try_get("device_id")?;
    let port_no: u8 = row.try_get("port_no")?;
    let status: &str = row.try_get("status")?;
    let port = sqlx::query_scalar::<_, Option<String>>(
        "SELECT current_order_id FROM device_port WHERE id = ? AND device_id = ? AND port_no = ? FOR UPDATE",
    ).bind(port_id).bind(board).bind(port_no).fetch_one(&mut *tx).await?;
    // 端口归属和业务订单号使用已保存的身份，避免影响后来占用的订单。
    if port.as_deref() != Some(row.try_get::<&str, _>("order_no")?) || status == "rejected" {
        tx.commit().await?;
        return Ok(None);
    }

    if status == "pending" {
        let changed = sqlx::query("UPDATE charge_command SET status = 'rejected', result_code = 254, ack_at = UTC_TIMESTAMP(3), \
            error = 'start authorization revoked before send' WHERE command_id = ? AND status = 'pending'")
            .bind(id).execute(&mut *tx).await?;
        if changed.rows_affected() != 1 {
            return Err(CommandError::Conflict);
        }
        sqlx::query("UPDATE device_port SET current_order_id = NULL WHERE id = ? AND current_order_id = ? AND status = 'idle'")
            .bind(port_id).bind(order).execute(&mut *tx).await?;
        tx.commit().await?;
        return Ok(None);
    }
    if status != "stopping" {
        sqlx::query("UPDATE charge_command SET status = 'stopping', error = 'central rejected device start' \
            WHERE command_id = ? AND status IN ('sent', 'acked')")
            .bind(id).execute(&mut *tx).await?;
    }
    let job = decode_job(row)?;
    tx.commit().await?;
    Ok(Some(job))
}

/// 筛选在线设备和仍可补偿的订单后才限量，发送前再次检查持久条件。
pub(super) async fn retry_batch(
    pool: &MySqlPool,
    registry: &Registry,
    stop: &CancellationToken,
) -> Result<(), CommandError> {
    let online = registry.online_devices();
    if online.is_empty() {
        return Ok(());
    }
    let mut query = QueryBuilder::<MySql>::new(
        "SELECT c.command_id, c.device_id, c.port_no, c.stop_session_id FROM charge_command c \
         JOIN device_port p ON p.id = c.port_id AND p.device_id = c.device_id AND p.port_no = c.port_no \
            AND p.current_order_id = c.order_no WHERE p.status IN ('idle', 'charging') \
         AND (",
    );
    query.push(START_ACK_OVERDUE).push(" OR (c.status = 'stopping' AND \
              (c.stop_sent_at IS NULL OR c.stop_sent_at < TIMESTAMPADD(SECOND, -10, UTC_TIMESTAMP(3))))) \
         AND c.device_id IN (",
    );
    let mut ids = query.separated(", ");
    for device in online {
        ids.push_bind(device);
    }
    query.push(") ORDER BY COALESCE(c.stop_sent_at, c.updated_at), c.command_id LIMIT 50");
    let rows = query.build().fetch_all(pool).await?;
    for row in rows {
        if stop.is_cancelled() {
            break;
        }
        let result = async {
            let job = decode_job(row)?;
            let _operation = registry.operation(&job.board).await;
            send(pool, registry, job, false).await
        }
        .await;
        if let Err(error) = result {
            tracing::warn!(%error, "启动补偿重试失败");
        }
    }
    Ok(())
}

fn decode_job(row: sqlx::mysql::MySqlRow) -> Result<Job, CommandError> {
    let session = from_hex(row.try_get("stop_session_id")?)?;
    let wire = platform::stop_frame(session, row.try_get("port_no")?)
        .map_err(|_| CommandError::Conflict)?;
    Ok(Job {
        id: row.try_get("command_id")?,
        board: row.try_get("device_id")?,
        wire,
    })
}

async fn send(
    pool: &MySqlPool,
    registry: &Registry,
    job: Job,
    immediate: bool,
) -> Result<(), CommandError> {
    if registry.connected(&job.board) && mark_stop_sent(pool, &job.id, immediate).await? {
        registry.send(&job.board, job.wire).await?;
    }
    Ok(())
}
