//! 已支付启动命令和端口占用。设备调用始终在事务提交之后。

use std::time::Duration;

use protocol_dc589::{Frame, StartCommand, platform};
use serde::{Deserialize, Serialize};
use sqlx::{MySql, MySqlPool, QueryBuilder, Row};
use tokio::time::timeout;
use uuid::Uuid;

use crate::device::Registry;

use super::CommandError;

/// 启动授权包含已冻结的设备额度、订单身份和在线卡信息。
#[derive(Default, Deserialize)]
#[serde(default)]
pub struct AuthorizedStart {
    pub order_no: String,
    pub device_id: String,
    charge_order_id: u64,
    payment_order_id: u64,
    user_id: u64,
    port_no: u8,
    charge_mode: u8,
    charge_quantity: u16,
    consumer_type: u8,
    card_number: u32,
    card_balance_units: u16,
}

#[derive(Serialize)]
pub struct StartReply {
    order_no: String,
    command_id: String,
    status: String,
    device_acknowledged: bool,
}

struct Reservation {
    command_id: String,
    status: String,
    start: Frame,
    stop: Frame,
}

/// 保存待执行命令，在线时在 TCP 发送前提交尝试。遇到未知发送结果只安排 STOP。
pub async fn start(
    pool: &MySqlPool,
    registry: &Registry,
    mut paid: AuthorizedStart,
) -> Result<StartReply, CommandError> {
    paid.normalize()?;
    let wire = paid.wire()?;
    let _operation = registry.operation(&paid.device_id).await;
    let mut command = reserve(pool, &paid, &wire).await?;
    if command.status == "pending" && registry.connected(&paid.device_id) {
        let written = sqlx::query("UPDATE charge_command SET status = 'sent', sent_at = UTC_TIMESTAMP(3) WHERE command_id = ? AND status = 'pending'")
            .bind(&command.command_id).execute(pool).await?;
        if written.rows_affected() == 1 {
            command.status = "sent".to_owned();
            if let Err(error) = registry.send(&paid.device_id, command.start).await {
                tracing::debug!(%error, "启动发送结果待核实，登记补偿");
                let prepared = timeout(
                    Duration::from_secs(5),
                    prepare_compensation(pool, &command.command_id),
                )
                .await
                .map_err(|error| CommandError::Dependency(error.into()))??;
                if prepared && mark_stop_sent(pool, &command.command_id, true).await? {
                    let _ = registry.send(&paid.device_id, command.stop).await;
                }
                command.status = current_status(pool, &command.command_id).await?;
            }
        } else {
            command.status = current_status(pool, &command.command_id).await?;
        }
    }
    Ok(StartReply {
        order_no: paid.order_no,
        command_id: command.command_id,
        device_acknowledged: command.status == "acked",
        status: command.status,
    })
}

async fn reserve(
    pool: &MySqlPool,
    paid: &AuthorizedStart,
    wire: &StartCommand,
) -> Result<Reservation, CommandError> {
    if let Some(command) = known(pool, paid, wire).await? {
        return Ok(command);
    }
    let mut tx = pool.begin().await?;
    let port = sqlx::query_as::<_, (u64, String)>(
        "SELECT p.id, p.port_code FROM device_port p JOIN device d ON d.device_id = p.device_id \
         JOIN vendor v ON v.id = d.vendor_id WHERE p.device_id = ? AND p.port_no = ? AND p.deleted_at IS NULL \
         AND p.status = 'idle' AND p.current_order_id IS NULL AND d.status = 'enabled' AND d.deleted_at IS NULL \
         AND v.status = 'enabled' AND v.deleted_at IS NULL LIMIT 1 FOR UPDATE",
    ).bind(&paid.device_id).bind(paid.port_no).fetch_optional(&mut *tx).await?;
    let Some((port_id, port_code)) = port else {
        // 其他进程可能刚占用了同一订单，结束旧事务后再次按授权身份读取。
        tx.rollback().await?;
        return known(pool, paid, wire).await?.ok_or(CommandError::Conflict);
    };
    let command_id = Uuid::new_v4().to_string();
    let stop_id = Uuid::new_v4().to_string();
    let mut start_session = [0; 6];
    let mut stop_session = [0; 6];
    for target in [&mut start_session, &mut stop_session] {
        getrandom::fill(target).map_err(|error| anyhow::anyhow!("生成命令会话号失败：{error}"))?;
    }
    let reservation = reservation(
        command_id.clone(),
        "pending".to_owned(),
        start_session,
        stop_session,
        wire,
    )?;
    let reserved = sqlx::query("UPDATE device_port SET current_order_id = ? WHERE id = ? AND status = 'idle' AND current_order_id IS NULL")
        .bind(&paid.order_no).bind(port_id).execute(&mut *tx).await?;
    if reserved.rows_affected() != 1 {
        return Err(CommandError::Conflict);
    }
    let insert = sqlx::query(
        "INSERT INTO charge_command (command_id, stop_command_id, charge_order_id, payment_order_id, order_no, user_id, \
         device_id, port_no, port_code, port_id, owns_port, status, session_id, stop_session_id, charge_mode, quantity, \
         consumer_type, card_number, card_balance_units) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, TRUE, 'pending', ?, ?, ?, ?, ?, ?, ?)",
    ).bind(&command_id).bind(stop_id).bind(paid.charge_order_id).bind(paid.payment_order_id).bind(&paid.order_no)
        .bind(paid.user_id).bind(&paid.device_id).bind(paid.port_no).bind(port_code).bind(port_id)
        .bind(hex::encode(start_session)).bind(hex::encode(stop_session)).bind(paid.charge_mode).bind(paid.charge_quantity)
        .bind(paid.consumer_type).bind(paid.card_number).bind(paid.card_balance_units).execute(&mut *tx).await;
    match insert {
        Ok(_) => {
            tx.commit().await?;
            Ok(reservation)
        }
        Err(error)
            if error
                .as_database_error()
                .is_some_and(|error| error.is_unique_violation()) =>
        {
            tx.rollback().await?;
            known(pool, paid, wire).await?.ok_or(CommandError::Conflict)
        }
        Err(error) => Err(error.into()),
    }
}

/// 重试时使用持久的同一授权和会话，禁止用新参数覆盖旧命令。
async fn known(
    pool: &MySqlPool,
    paid: &AuthorizedStart,
    wire: &StartCommand,
) -> Result<Option<Reservation>, CommandError> {
    let row = sqlx::query(
        "SELECT command_id, CAST(status AS CHAR) AS status, charge_order_id, payment_order_id, user_id, device_id, \
         port_no, charge_mode, quantity, consumer_type, card_number, card_balance_units, session_id, stop_session_id \
         FROM charge_command WHERE order_no = ? LIMIT 1",
    ).bind(&paid.order_no).fetch_optional(pool).await?;
    let Some(row) = row else {
        return Ok(None);
    };
    if row.try_get::<u64, _>("charge_order_id")? != paid.charge_order_id
        || row.try_get::<u64, _>("payment_order_id")? != paid.payment_order_id
        || row.try_get::<u64, _>("user_id")? != paid.user_id
        || row.try_get::<String, _>("device_id")? != paid.device_id
        || row.try_get::<u8, _>("port_no")? != paid.port_no
        || row.try_get::<u8, _>("charge_mode")? != paid.charge_mode
        || row.try_get::<u16, _>("quantity")? != paid.charge_quantity
        || row.try_get::<u8, _>("consumer_type")? != paid.consumer_type
        || row.try_get::<u32, _>("card_number")? != paid.card_number
        || row.try_get::<u16, _>("card_balance_units")? != paid.card_balance_units
    {
        return Err(CommandError::Conflict);
    }
    let start = from_hex(row.try_get("session_id")?)?;
    let stop = from_hex(row.try_get("stop_session_id")?)?;
    Ok(Some(reservation(
        row.try_get("command_id")?,
        row.try_get("status")?,
        start,
        stop,
        wire,
    )?))
}

pub(super) fn from_hex(encoded: Option<String>) -> Result<[u8; 6], CommandError> {
    let mut result = [0; 6];
    let encoded = encoded.ok_or(CommandError::Conflict)?;
    hex::decode_to_slice(encoded, &mut result).map_err(|_| CommandError::Conflict)?;
    Ok(result)
}

fn reservation(
    command_id: String,
    status: String,
    start_session: [u8; 6],
    stop_session: [u8; 6],
    wire: &StartCommand,
) -> Result<Reservation, CommandError> {
    let start = platform::start_frame(start_session, wire).map_err(|_| CommandError::Conflict)?;
    let stop = platform::stop_frame(stop_session, wire.port).map_err(|_| CommandError::Conflict)?;
    Ok(Reservation {
        command_id,
        status,
        start,
        stop,
    })
}

async fn current_status(pool: &MySqlPool, id: &str) -> Result<String, sqlx::Error> {
    sqlx::query_scalar("SELECT CAST(status AS CHAR) FROM charge_command WHERE command_id = ?")
        .bind(id)
        .fetch_one(pool)
        .await
}

/// TCP 写入超时仅说明本地结果未知，已提交的设备回执优先。
async fn prepare_compensation(pool: &MySqlPool, id: &str) -> Result<bool, sqlx::Error> {
    let updated = sqlx::query("UPDATE charge_command SET status = 'stopping', error = 'uncertain TCP write' WHERE command_id = ? AND status = 'sent'")
        .bind(id).execute(pool).await?;
    Ok(updated.rows_affected() == 1)
}

// 留出一分钟等待 START 回执。进程中断和回执丢失均按结果未知处理。
pub(super) const START_ACK_OVERDUE: &str = "(c.status = 'sent' AND COALESCE(c.sent_at,c.updated_at) <= UTC_TIMESTAMP(3) - INTERVAL 1 MINUTE)";

/// 持久登记补偿并确认端口仍属于原订单。回执先到则不改变已确认的命令。
pub(super) async fn mark_stop_sent(
    pool: &MySqlPool,
    id: &str,
    immediate: bool,
) -> Result<bool, sqlx::Error> {
    let mut update = QueryBuilder::<MySql>::new(
        "UPDATE charge_command c JOIN device_port p ON p.id = c.port_id AND p.device_id = c.device_id AND p.port_no = c.port_no
         SET c.status = 'stopping', c.stop_sent_at = UTC_TIMESTAMP(3),
             c.error = COALESCE(c.error, 'START acknowledgement timed out')
         WHERE c.command_id = ",
    );
    update.push_bind(id)
        .push(" AND p.current_order_id = c.order_no AND p.status IN ('idle', 'charging') AND (")
        .push(START_ACK_OVERDUE)
        .push(" OR (c.status = 'stopping' AND (")
        .push_bind(immediate)
        .push(" OR c.stop_sent_at IS NULL OR c.stop_sent_at < TIMESTAMPADD(SECOND, -10, UTC_TIMESTAMP(3)))))");
    let updated = update.build().execute(pool).await?;
    Ok(updated.rows_affected() == 1)
}

impl AuthorizedStart {
    fn normalize(&mut self) -> Result<(), CommandError> {
        if self.consumer_type == 0 {
            self.consumer_type = 2;
        }
        if self.charge_order_id == 0
            || self.payment_order_id == 0
            || self.order_no.is_empty()
            || self.user_id == 0
            || self.device_id.is_empty()
            || self.port_no == 0
            || self.charge_quantity == 0
            || !matches!(self.charge_mode, 0 | 1 | 4)
            || (self.charge_mode != 1 && self.charge_quantity > 4320)
            || !matches!(self.consumer_type, 2 | 3)
            || (self.consumer_type == 3 && self.card_number == 0)
            || (self.consumer_type == 2 && (self.card_number != 0 || self.card_balance_units != 0))
        {
            return Err(CommandError::Conflict);
        }
        Ok(())
    }

    fn wire(&self) -> Result<StartCommand, CommandError> {
        let digits = format!("{:016}", self.charge_order_id);
        let mut order = [0; 8];
        if digits.len() != 16 {
            return Err(CommandError::Conflict);
        }
        hex::decode_to_slice(digits, &mut order).map_err(|_| CommandError::Conflict)?;
        Ok(StartCommand {
            port: self.port_no,
            order,
            mode: self.charge_mode,
            consumer: self.consumer_type,
            quantity: self.charge_quantity,
            card: self.card_number,
            card_balance: self.card_balance_units,
        })
    }
}
