//! DC589 监听、设备连接替换与每连接串行处理。

mod registry;

pub use registry::Registry;

use std::{
    net::SocketAddr,
    sync::{
        Arc,
        atomic::{AtomicU64, Ordering},
    },
    time::Duration,
};

use anyhow::{Context, Result, ensure};
use futures_util::{SinkExt, StreamExt};
use protocol_dc589::{Codec, Frame, platform};
use sqlx::MySqlPool;
use time::OffsetDateTime;
use tokio::{
    net::{TcpListener, TcpStream},
    sync::{Semaphore, mpsc},
    task::JoinSet,
    time::{Instant, sleep_until, timeout},
};
use tokio_util::{codec::Framed, sync::CancellationToken};

use crate::{
    outbox,
    repo::{self, Event, LatestSamples, SessionAudit},
};

/// 空闲与充电状态分别使用现有 Go 适配器的 60 秒和 15 秒心跳周期。
const IDLE_HEARTBEAT: u16 = 60;
const CHARGING_HEARTBEAT: u16 = 15;
const REGISTER_TIMEOUT: Duration = Duration::from_secs(30);
const WRITE_TIMEOUT: Duration = Duration::from_secs(5);
const AUDIT_TIMEOUT: Duration = Duration::from_secs(5);

/// 共享设备容量和接入计数，供内部指标查询。
pub struct ConnectionLimit {
    capacity: usize,
    permits: Arc<Semaphore>,
    accepted: AtomicU64,
    rejected: AtomicU64,
}

impl ConnectionLimit {
    /// 建立非零 TCP 连接上限，许可在连接任务退出时归还。
    pub fn new(capacity: usize) -> Self {
        Self {
            capacity,
            permits: Arc::new(Semaphore::new(capacity)),
            accepted: AtomicU64::new(0),
            rejected: AtomicU64::new(0),
        }
    }

    /// 生成监听层 Prometheus 指标，当前连接数包含尚未注册的连接。
    pub fn metrics(&self) -> String {
        let current = self.capacity - self.permits.available_permits();
        let accepted = self.accepted.load(Ordering::Relaxed);
        let rejected = self.rejected.load(Ordering::Relaxed);
        format!(
            concat!(
                "# TYPE gateway_tcp_connections gauge\n",
                "gateway_tcp_connections {}\n",
                "# TYPE gateway_tcp_connections_accepted_total counter\n",
                "gateway_tcp_connections_accepted_total {}\n",
                "# TYPE gateway_tcp_connections_rejected_total counter\n",
                "gateway_tcp_connections_rejected_total {}\n",
            ),
            current, accepted, rejected
        )
    }
}

/// 设备监听和会话共享依赖，连接各自持有独立的收发状态。
#[derive(Clone)]
pub struct Runtime {
    pub db: MySqlPool,
    pub outbox: outbox::Table,
    pub connections: Arc<ConnectionLimit>,
    pub latest: Arc<LatestSamples>,
    pub registry: Arc<Registry>,
}

/// 为每个接入连接持有一个许可。到达上限就关闭新连接，避免等待队列增长。
pub async fn serve(
    listener: TcpListener,
    runtime: Runtime,
    stop: CancellationToken,
    stop_connections: CancellationToken,
) -> Result<()> {
    let mut connections = JoinSet::new();
    let outcome = loop {
        tokio::select! {
            biased;
            _ = stop.cancelled() => break Ok(()),
            Some(exit) = connections.join_next(), if !connections.is_empty() => {
                if let Err(error) = exit {
                    tracing::warn!(%error, "设备连接任务意外终止");
                }
            }
            accepted = listener.accept() => {
                let (socket, remote) = match accepted {
                    Ok(connection) => connection,
                    Err(error) => break Err(error).context("接受设备 TCP 连接"),
                };
                let Ok(permit) = runtime.connections.permits.clone().try_acquire_owned() else {
                    runtime.connections.rejected.fetch_add(1, Ordering::Relaxed);
                    continue;
                };
                runtime.connections.accepted.fetch_add(1, Ordering::Relaxed);
                let runtime = runtime.clone();
                let stop = stop_connections.clone();
                connections.spawn(async move {
                    if let Err(error) = serve_device(socket, remote, &runtime, stop).await {
                        tracing::debug!(error = %format_args!("{error:#}"), "设备连接结束");
                    }
                    drop(permit);
                });
            }
        }
    };
    drop(listener);
    stop.cancel();
    while let Some(exit) = connections.join_next().await {
        if let Err(error) = exit {
            tracing::warn!(%error, "设备连接任务意外终止");
        }
    }
    outcome
}

/// 完成注册后交换帧。关闭连接后单独保存审计，使进程取消不会中止审计写入。
async fn serve_device(
    socket: TcpStream,
    remote: SocketAddr,
    runtime: &Runtime,
    stop: CancellationToken,
) -> Result<()> {
    socket.set_nodelay(true)?;
    let mut channel = Framed::new(socket, Codec);
    let (board, charging) = tokio::select! {
        biased;
        _ = stop.cancelled() => return Ok(()),
        result = authorize(&mut channel, &runtime.db) => result?,
    };
    let mut id = [0; 6];
    getrandom::fill(&mut id).map_err(|error| anyhow::anyhow!("生成设备会话号失败：{error}"))?;
    let superseded = CancellationToken::new();
    let mut sends = runtime.registry.attach(&board, id, superseded.clone());
    let now = OffsetDateTime::now_utc();
    let mut audit = SessionAudit {
        id,
        remote,
        started: now,
        last_active: now,
        bytes_in: 0,
        bytes_out: 0,
        frames_in: 0,
        frames_out: 0,
    };
    let (reason, result) = tokio::select! {
        biased;
        _ = stop.cancelled() => ("context_ended", Ok(())),
        _ = superseded.cancelled() => ("replaced", Ok(())),
        result = exchange(&mut channel, runtime, &board, &mut audit, charging, &mut sends) => match result {
            Ok(reason) => (reason, Ok(())),
            Err(error) => ("protocol_error", Err(error)),
        },
    };
    drop(channel);
    drop(sends);
    runtime.registry.detach(&board, id);
    match timeout(
        AUDIT_TIMEOUT,
        repo::record_session(&runtime.db, &board, &audit, reason),
    )
    .await
    {
        Ok(Ok(())) => {}
        Ok(Err(error)) => tracing::warn!(%error, "保存设备会话审计失败"),
        Err(_) => tracing::warn!("保存设备会话审计超时"),
    }
    result
}

/// 首帧必须为 A0，设备与厂商登记通过并提交后才允许发送 A1。
async fn authorize(
    channel: &mut Framed<TcpStream, Codec>,
    db: &MySqlPool,
) -> Result<(String, bool)> {
    let first = timeout(REGISTER_TIMEOUT, channel.next())
        .await?
        .context("设备未发送注册帧")??;
    let registration = platform::parse_registration(&first)?;
    let charging = repo::register(db, &registration)
        .await?
        .context("设备或厂商未启用 DC589")?;
    Ok((registration.board_id, charging))
}

/// 每个会话顺序读帧、提交事件及回复。读截止时间为当前心跳周期的三倍。
async fn exchange(
    channel: &mut Framed<TcpStream, Codec>,
    runtime: &Runtime,
    board: &str,
    audit: &mut SessionAudit,
    charging: bool,
    writes: &mut mpsc::Receiver<registry::Transmission>,
) -> Result<&'static str> {
    let db = &runtime.db;
    let outbox = runtime.outbox;
    let mut period = heartbeat_period(charging);
    send(
        channel,
        audit,
        platform::registration_reply(audit.id, OffsetDateTime::now_utc())?,
    )
    .await?;
    send(
        channel,
        audit,
        platform::set_heartbeat(audit.id, period, true)?,
    )
    .await?;
    let mut read_by = Instant::now() + Duration::from_secs(u64::from(period) * 3);
    loop {
        let frame = tokio::select! {
            _ = sleep_until(read_by) => return Ok("read_timeout"),
            inbound = channel.next() => match inbound {
                None => return Ok("device_closed"),
                Some(frame) => frame?,
            },
            outgoing = writes.recv() => {
                let Some(outgoing) = outgoing else { return Ok("device_closed"); };
                let result = send(channel, audit, outgoing.frame).await;
                let sent = result.is_ok();
                let _ = outgoing.done.send(result);
                ensure!(sent, "设备命令写入失败");
                continue;
            }
        };
        let now = OffsetDateTime::now_utc();
        audit.frames_in += 1;
        audit.bytes_in += frame.data.len() as u64;
        audit.last_active = now;
        match frame.command {
            platform::HEARTBEAT => {
                let heartbeat = platform::parse_heartbeat(&frame)?;
                ensure!(heartbeat.board_id == board, "A4 板号与注册会话不一致");
                let samples = repo::record_event(
                    db,
                    outbox,
                    board,
                    &frame,
                    Event::Heartbeat(&heartbeat),
                    now,
                )
                .await?;
                runtime.latest.record(samples, OffsetDateTime::now_utc());
                send(channel, audit, platform::heartbeat_reply(frame.session)).await?;
                if let Some(telemetry) = heartbeat.telemetry {
                    let charging =
                        !telemetry.meters.is_empty() || telemetry.port_states.contains(&1);
                    let next = heartbeat_period(charging);
                    if next != period {
                        send(
                            channel,
                            audit,
                            platform::set_heartbeat(audit.id, next, true)?,
                        )
                        .await?;
                        period = next;
                    }
                }
            }
            platform::TIME_REQUEST => {
                ensure!(frame.data.len() == 6, "A8 校时载荷必须为六字节");
                repo::record_event(db, outbox, board, &frame, Event::Clock, now).await?;
                send(
                    channel,
                    audit,
                    platform::clock_reply(frame.session, OffsetDateTime::now_utc())?,
                )
                .await?;
            }
            protocol_dc589::FAULT => {
                let report = platform::parse_fault(&frame)?;
                repo::record_event(
                    db,
                    outbox,
                    board,
                    &frame,
                    Event::Fault {
                        port: report.port,
                        code: report.code,
                    },
                    now,
                )
                .await?;
                send(
                    channel,
                    audit,
                    platform::fault_reply(frame.session, report.port),
                )
                .await?;
            }
            platform::START_RECEIPT | platform::STOP_RECEIPT => {
                let report = platform::parse_command_receipt(&frame)?;
                let event = if frame.command == platform::START_RECEIPT {
                    Event::Start {
                        port: report.port,
                        code: report.code,
                    }
                } else {
                    Event::Stop {
                        port: report.port,
                        code: report.code,
                    }
                };
                repo::record_event(db, outbox, board, &frame, event, now).await?;
            }
            platform::CHARGE_ENDED => {
                let report = platform::parse_end_report(&frame)?;
                repo::record_event(db, outbox, board, &frame, Event::End(&report), now).await?;
                send(
                    channel,
                    audit,
                    platform::end_report_reply(frame.session, report.port),
                )
                .await?;
            }
            platform::CARD_SWIPE | platform::CARD_BALANCE_REQUEST => {
                let (number, port) = if frame.command == platform::CARD_SWIPE {
                    let swipe = platform::parse_card_swipe(&frame)?;
                    (swipe.number, Some(swipe.port))
                } else {
                    (platform::parse_card_balance(&frame)?, None)
                };
                repo::record_event(
                    db,
                    outbox,
                    board,
                    &frame,
                    Event::Card {
                        id: uuid::Uuid::new_v4(),
                        number,
                        port,
                    },
                    now,
                )
                .await?;
            }
            platform::REMOTE_CONTROL_RESULT => {
                let code = platform::remote_result(&frame)?;
                repo::record_event(db, outbox, board, &frame, Event::Remote { code }, now).await?;
            }
            platform::BAND_REPORT => {
                let meter = platform::band_meter(&frame)?;
                let event = Event::Band {
                    id: uuid::Uuid::new_v4(),
                    meter: &meter,
                };
                repo::record_event(db, outbox, board, &frame, event, now).await?;
            }
            command => {
                if let Some(code) = platform::config_result(&frame) {
                    repo::record_event(
                        db,
                        outbox,
                        board,
                        &frame,
                        Event::Configuration { code },
                        now,
                    )
                    .await?;
                } else {
                    tracing::debug!(%command, "设备指令暂未接入");
                }
            }
        }
        read_by = Instant::now() + Duration::from_secs(u64::from(period) * 3);
    }
}

/// 依据设备是否在充选择申请的周期，单位秒。
fn heartbeat_period(charging: bool) -> u16 {
    if charging {
        CHARGING_HEARTBEAT
    } else {
        IDLE_HEARTBEAT
    }
}

/// 限制每次写入的等待时间，成功后累计发出的负载字节及帧数。
async fn send(
    channel: &mut Framed<TcpStream, Codec>,
    audit: &mut SessionAudit,
    frame: Frame,
) -> Result<()> {
    let bytes = frame.data.len() as u64;
    timeout(WRITE_TIMEOUT, channel.send(frame)).await??;
    audit.frames_out += 1;
    audit.bytes_out += bytes;
    audit.last_active = OffsetDateTime::now_utc();
    Ok(())
}
