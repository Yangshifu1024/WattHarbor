//! 在设备事件事务中应用匹配的启动与停止回执。

use anyhow::{Context, Result, ensure};
use sqlx::{MySql, Transaction};
use time::PrimitiveDateTime;

/// 同时匹配设备、端口和已持久会话。迟到或重复回执不改变新订单占用。
pub(super) async fn start(
    tx: &mut Transaction<'_, MySql>,
    board: &str,
    port: u8,
    session: &[u8; 6],
    code: u8,
    at: PrimitiveDateTime,
) -> Result<()> {
    let command = sqlx::query_as::<_, (String, String, Option<u64>, String)>(
        "SELECT command_id, order_no, port_id, CAST(status AS CHAR) FROM charge_command \
         WHERE device_id = ? AND port_no = ? AND session_id = ? LIMIT 1 FOR UPDATE",
    )
    .bind(board)
    .bind(port)
    .bind(hex::encode(session))
    .fetch_optional(&mut **tx)
    .await?;
    let Some((command, order, port_id, status)) = command else {
        return Ok(());
    };
    let port_id = port_id
        .filter(|id| *id > 0)
        .context("启动回执缺少已登记端口主键")?;
    if code == 0 && status == "sent" {
        let command = sqlx::query("UPDATE charge_command SET status = 'acked', error = NULL, result_code = 0, ack_at = ? WHERE command_id = ? AND status = 'sent'")
            .bind(at).bind(&command).execute(&mut **tx).await?;
        ensure!(command.rows_affected() == 1, "启动命令状态已变化");
        let port = sqlx::query("UPDATE device_port SET status = 'charging' WHERE id = ? AND current_order_id = ? AND status = 'idle'")
            .bind(port_id).bind(&order).execute(&mut **tx).await?;
        ensure!(port.rows_affected() == 1, "启动回执与当前端口占用不一致");
    }
    if code != 0 && matches!(status.as_str(), "sent" | "stopping") {
        sqlx::query("UPDATE charge_command SET status = 'rejected', error = ?, result_code = ?, ack_at = ? WHERE command_id = ? AND status IN ('sent', 'stopping')")
            .bind(format!("device rejected START code {code}")).bind(code).bind(at).bind(&command)
            .execute(&mut **tx).await?;
        sqlx::query("UPDATE device_port SET current_order_id = NULL WHERE id = ? AND current_order_id = ? AND status = 'idle'")
            .bind(port_id).bind(&order).execute(&mut **tx).await?;
    }
    Ok(())
}

/// 先应用启动补偿的停止回执，再检查独立用户停机命令。
pub(super) async fn stop(
    tx: &mut Transaction<'_, MySql>,
    board: &str,
    port: u8,
    session: &[u8; 6],
    code: u8,
    at: PrimitiveDateTime,
) -> Result<()> {
    let session = hex::encode(session);
    let accepted = matches!(code, 0x01 | 0x10);
    let command = sqlx::query_as::<_, (String, String, Option<u64>)>(
        "SELECT command_id, order_no, port_id FROM charge_command \
         WHERE device_id = ? AND port_no = ? AND stop_session_id = ? AND status = 'stopping' LIMIT 1 FOR UPDATE",
    ).bind(board).bind(port).bind(&session).fetch_optional(&mut **tx).await?;
    if let Some((command, order, port_id)) = command
        && accepted
    {
        let port_id = port_id
            .filter(|id| *id > 0)
            .context("补偿命令缺少已登记端口主键")?;
        let command = sqlx::query("UPDATE charge_command SET status = 'rejected', result_code = 254, ack_at = ?, error = 'STOP compensation confirmed' WHERE command_id = ? AND status = 'stopping'")
            .bind(at).bind(&command).execute(&mut **tx).await?;
        ensure!(command.rows_affected() == 1, "启动补偿命令状态已变化");
        let port = sqlx::query("UPDATE device_port SET status = 'idle', current_order_id = NULL WHERE id = ? AND current_order_id = ? AND status IN ('idle', 'charging')")
            .bind(port_id).bind(&order).execute(&mut **tx).await?;
        ensure!(port.rows_affected() == 1, "补偿回执与当前端口占用不一致");
    }

    let stop = sqlx::query_scalar::<_, String>(
        "SELECT command_id FROM charge_stop_command WHERE device_id = ? AND port_no = ? AND session_id = ? AND status = 'sent' LIMIT 1 FOR UPDATE",
    ).bind(board).bind(port).bind(&session).fetch_optional(&mut **tx).await?;
    if let Some(command) = stop {
        if accepted {
            sqlx::query("UPDATE charge_stop_command SET status = 'acked', result_code = ? WHERE command_id = ? AND status = 'sent'")
                .bind(code).bind(&command).execute(&mut **tx).await?;
        } else {
            sqlx::query("UPDATE charge_stop_command SET status = 'rejected', result_code = ?, rejected_at = ? WHERE command_id = ? AND status = 'sent'")
                .bind(code).bind(at).bind(&command).execute(&mut **tx).await?;
        }
    }
    Ok(())
}
