//! 让发送任务等待数据库连接，设备任务在独立连接提交真实 B8 事件。

use super::*;
use crate::{commands, outbox, repo};
use backend_infra::mysql::{self, Isolation, PoolLimits};
use protocol_dc589::platform;
use serde_json::json;
use sqlx::MySqlPool;

#[tokio::test]
#[ignore = "需要隔离 Gateway MySQL"]
async fn successful_start_receipt_wins_before_timeout_compensation() -> Result<()> {
    run_case(true).await
}

#[tokio::test]
#[ignore = "需要隔离 Gateway MySQL"]
async fn timeout_compensation_wins_before_late_start_receipt() -> Result<()> {
    run_case(false).await
}

async fn run_case(receipt_first: bool) -> Result<()> {
    let url = std::env::var("TEST_GATEWAY_MYSQL_URL")?;
    let ca = std::path::PathBuf::from(std::env::var("TEST_MYSQL_CA")?);
    let connect = || {
        mysql::connect(
            &url,
            &ca,
            PoolLimits {
                max_connections: 1,
                ..Default::default()
            },
            Isolation::ReadCommitted,
        )
    };
    let (sender, device) = tokio::try_join!(connect(), connect())?;
    let id = uuid::Uuid::new_v4().as_u128() as u64 % 9_000_000_000_000_000 + 1;
    let board = format!("race-{id}");
    let mut tx = device.begin().await?;
    let port = sqlx::query(
        "INSERT INTO device_port (device_id,port_no,port_code,current_order_id) VALUES (?,1,?,?)",
    )
    .bind(&board)
    .bind(&board)
    .bind(&board)
    .execute(&mut *tx)
    .await?
    .last_insert_id();
    sqlx::query("INSERT INTO charge_command (command_id,stop_command_id,charge_order_id,payment_order_id,order_no,user_id,device_id,port_no,port_code,port_id,owns_port,session_id,stop_session_id) VALUES (?,UUID(),?,?,?,3,?,1,?,?,1,'010203040506','020304050607')")
        .bind(&board).bind(id).bind(id).bind(&board).bind(&board).bind(&board).bind(port).execute(&mut *tx).await?;
    tx.commit().await?;

    let outcome = interleave(&sender, &device, &board, id, receipt_first).await;
    let mut tx = device.begin().await?;
    sqlx::query("DELETE o FROM event_outbox o JOIN device_event e ON e.event_key=o.event_id WHERE e.device_id=?").bind(&board).execute(&mut *tx).await?;
    sqlx::query("DELETE FROM device_event WHERE device_id=?")
        .bind(&board)
        .execute(&mut *tx)
        .await?;
    sqlx::query("DELETE FROM charge_command WHERE command_id=?")
        .bind(&board)
        .execute(&mut *tx)
        .await?;
    sqlx::query("DELETE FROM device_port WHERE id=?")
        .bind(port)
        .execute(&mut *tx)
        .await?;
    tx.commit().await?;
    outcome
}

async fn interleave(
    sender: &MySqlPool,
    device: &MySqlPool,
    board: &str,
    id: u64,
    receipt_first: bool,
) -> Result<()> {
    let registry = Registry::default();
    let mut writes = registry.attach(board, [0; 6], CancellationToken::new());
    let paid = serde_json::from_value(json!({"charge_order_id":id, "payment_order_id":id,
        "order_no":board,"user_id":3,"device_id":board,"port_no":1,"charge_mode":4,"charge_quantity":1}))?;
    let start = commands::start(sender, &registry, paid);
    tokio::pin!(start);
    let mut write = tokio::select! {
        outgoing = writes.recv() => outgoing.context("缺少 START")?,
        result = &mut start => anyhow::bail!("START 提前结束：{:?}", result.err()),
    };
    // 占住发送池的唯一连接，明确控制 B8 事务能否先于超时补偿提交。
    let gate = sender.acquire().await?;
    tokio::select! {
        result = &mut start => anyhow::bail!("补偿越过连接闸门：{:?}", result.err()),
        _ = write.done.closed() => {}
    }
    anyhow::ensure!(write.done.send(Ok(())).is_err(), "START 写等待应已超时");
    let b8 = Frame {
        command: platform::START_RECEIPT,
        session: write.frame.session,
        data: vec![0, 1],
    };
    let ack = platform::parse_command_receipt(&b8)?;
    let record = || {
        repo::record_event(
            device,
            outbox::Table::Dedicated,
            board,
            &b8,
            repo::Event::Start {
                port: ack.port,
                code: ack.code,
            },
            time::OffsetDateTime::now_utc(),
        )
    };
    if receipt_first {
        record().await?;
    }
    drop(gate);

    let (reply, stop) = tokio::select! {
        result = &mut start => (result?, None),
        outgoing = writes.recv() => {
            let stop = outgoing.context("设备通道已关闭")?;
            let _ = stop.done.send(Ok(()));
            (start.await?, Some(stop.frame))
        }
    };
    if !receipt_first {
        record().await?;
    }
    let reply = serde_json::to_value(reply)?;
    let (status, port, marked): (String, String, bool) = sqlx::query_as(
        "SELECT CAST(c.status AS CHAR),CAST(p.status AS CHAR),c.stop_sent_at IS NOT NULL FROM charge_command c JOIN device_port p ON c.port_id=p.id AND c.order_no=p.current_order_id WHERE c.command_id=?"
    ).bind(board).fetch_one(device).await?;
    let (expected, expected_port, expected_stop) = if receipt_first {
        ("acked", "charging", None)
    } else {
        (
            "stopping",
            "idle",
            Some(platform::stop_frame([2, 3, 4, 5, 6, 7], 1)?),
        )
    };
    anyhow::ensure!(
        status == expected
            && port == expected_port
            && marked == expected_stop.is_some()
            && stop == expected_stop
            && reply["status"] == expected
            && reply["device_acknowledged"] == receipt_first,
        "回执先提交={receipt_first}，命令={status}，端口={port}，已登记 STOP={marked}，出站帧={stop:?}，启动响应={reply}"
    );
    Ok(())
}
