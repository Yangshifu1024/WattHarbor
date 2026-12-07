//! DC589 监听、设备连接替换与每连接串行处理。

mod registry;

pub use registry::Registry;

use std::{
    io::ErrorKind,
    net::SocketAddr,
    pin::Pin,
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
    time::{Instant, sleep, sleep_until, timeout},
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
/// accept() 遇到资源或系统瞬态错误时的退避起点与上限（单位：毫秒/秒）。
/// 瞬时抖动按 50ms 快速重试，持续资源耗尽时指数降频至 1s，避免忙等与日志风暴。
const ACCEPT_BACKOFF_INITIAL: Duration = Duration::from_millis(50);
const ACCEPT_BACKOFF_MAX: Duration = Duration::from_secs(1);

/// 共享设备容量、接入计数与 accept 瞬态错误计数，供内部指标查询。
pub struct ConnectionLimit {
    capacity: usize,
    permits: Arc<Semaphore>,
    accepted: AtomicU64,
    rejected: AtomicU64,
    accept_connection_errors: AtomicU64,
    accept_resource_errors: AtomicU64,
}

impl ConnectionLimit {
    /// 建立非零 TCP 连接上限，许可在连接任务退出时归还。
    pub fn new(capacity: usize) -> Self {
        Self {
            capacity,
            permits: Arc::new(Semaphore::new(capacity)),
            accepted: AtomicU64::new(0),
            rejected: AtomicU64::new(0),
            accept_connection_errors: AtomicU64::new(0),
            accept_resource_errors: AtomicU64::new(0),
        }
    }

    /// 生成监听层 Prometheus 指标，当前连接数包含尚未注册的连接。
    pub fn metrics(&self) -> String {
        let current = self.capacity - self.permits.available_permits();
        let accepted = self.accepted.load(Ordering::Relaxed);
        let rejected = self.rejected.load(Ordering::Relaxed);
        let connection_errors = self.accept_connection_errors.load(Ordering::Relaxed);
        let resource_errors = self.accept_resource_errors.load(Ordering::Relaxed);
        format!(
            concat!(
                "# TYPE gateway_tcp_connections gauge\n",
                "gateway_tcp_connections {}\n",
                "# TYPE gateway_tcp_connections_accepted_total counter\n",
                "gateway_tcp_connections_accepted_total {}\n",
                "# TYPE gateway_tcp_connections_rejected_total counter\n",
                "gateway_tcp_connections_rejected_total {}\n",
                "# TYPE gateway_tcp_accept_errors_total counter\n",
                "gateway_tcp_accept_errors_total{{kind=\"connection\"}} {}\n",
                "gateway_tcp_accept_errors_total{{kind=\"resource\"}} {}\n",
            ),
            current, accepted, rejected, connection_errors, resource_errors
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

/// accept() 返回错误后的恢复策略。
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum AcceptErrorAction {
    /// 单条入站连接异常中断等连接级瞬态错误，记录 warn 日志后立即继续监听。
    Continue,
    /// 文件描述符耗尽（EMFILE/ENFILE）、内核缓冲不足或其余未知瞬态系统错误，
    /// 记录 error 日志并按有界指数退避后继续监听，不终止 Gateway 进程。
    Backoff,
}

/// 区分连接级瞬态错误与资源/系统瞬态错误。
///
/// 在 Rust 标准库中，EMFILE/ENFILE 等资源耗尽错误常映射到 ErrorKind::Other，
/// 因此除已知连接级瞬态错误外统一归入 Backoff 兜底，避免单次抖动导致全站掉线。
fn classify_accept_error(error: &std::io::Error) -> AcceptErrorAction {
    match error.kind() {
        ErrorKind::ConnectionRefused
        | ErrorKind::ConnectionAborted
        | ErrorKind::ConnectionReset
        | ErrorKind::Interrupted
        | ErrorKind::WouldBlock
        | ErrorKind::NetworkDown
        | ErrorKind::NetworkUnreachable
        | ErrorKind::HostUnreachable
        | ErrorKind::TimedOut => AcceptErrorAction::Continue,
        _ => AcceptErrorAction::Backoff,
    }
}

/// 抽象设备 TCP 监听来源，便于在单元测试中确定性注入各类 accept() 错误而无需修改进程 ulimit。
trait AcceptSource {
    type Stream: Send + 'static;

    fn accept(
        &mut self,
    ) -> impl Future<Output = std::io::Result<(Self::Stream, SocketAddr)>> + Send;
}

impl AcceptSource for TcpListener {
    type Stream = TcpStream;

    fn accept(
        &mut self,
    ) -> impl Future<Output = std::io::Result<(Self::Stream, SocketAddr)>> + Send {
        TcpListener::accept(self)
    }
}

/// 为每个接入连接持有一个许可。到达上限就关闭新连接，避免等待队列增长。
pub async fn serve(
    listener: TcpListener,
    runtime: Runtime,
    stop: CancellationToken,
    stop_connections: CancellationToken,
) -> Result<()> {
    let limit = runtime.connections.clone();
    accept_loop(listener, limit, stop, sleep, move |socket, remote| {
        let runtime = runtime.clone();
        let stop = stop_connections.clone();
        async move {
            if let Err(error) = serve_device(socket, remote, &runtime, stop).await {
                tracing::debug!(error = %format_args!("{error:#}"), "设备连接结束");
            }
        }
    })
    .await
}

/// 持续接受设备连接并将瞬态 accept 错误限制在监听循环内部。
///
/// 退避计时器并入主 select!：退避期间暂停调用 accept()，同时保持对 stop 取消信号与
/// 已结束连接回收的即时响应。退出循环后立即释放监听器、取消 stop 并等待全部已受理连接收尾。
async fn accept_loop<L, F, Fut, W, Wait>(
    mut listener: L,
    limit: Arc<ConnectionLimit>,
    stop: CancellationToken,
    mut wait: W,
    mut handle: F,
) -> Result<()>
where
    L: AcceptSource,
    F: FnMut(L::Stream, SocketAddr) -> Fut,
    Fut: Future<Output = ()> + Send + 'static,
    W: FnMut(Duration) -> Wait,
    Wait: Future<Output = ()> + Send + 'static,
{
    let mut connections = JoinSet::new();
    let mut backoff: Option<Pin<Box<Wait>>> = None;
    let mut next_backoff = ACCEPT_BACKOFF_INITIAL;
    loop {
        tokio::select! {
            biased;
            _ = stop.cancelled() => break,
            Some(exit) = connections.join_next(), if !connections.is_empty() => {
                if let Err(error) = exit {
                    tracing::warn!(%error, "设备连接任务意外终止");
                }
            }
            _ = async {
                if let Some(timer) = backoff.as_mut() {
                    timer.await;
                }
            }, if backoff.is_some() => {
                backoff = None;
            }
            accepted = listener.accept(), if backoff.is_none() => {
                let (socket, remote) = match accepted {
                    Ok(connection) => {
                        next_backoff = ACCEPT_BACKOFF_INITIAL;
                        connection
                    }
                    Err(error) => {
                        let kind = error.kind();
                        let os_error = error.raw_os_error();
                        match classify_accept_error(&error) {
                            AcceptErrorAction::Continue => {
                                limit.accept_connection_errors.fetch_add(1, Ordering::Relaxed);
                                tracing::warn!(
                                    %error,
                                    ?kind,
                                    ?os_error,
                                    "接受设备 TCP 连接遇到连接级瞬态错误，忽略并继续监听"
                                );
                            }
                            AcceptErrorAction::Backoff => {
                                limit.accept_resource_errors.fetch_add(1, Ordering::Relaxed);
                                let delay = next_backoff;
                                next_backoff = next_backoff
                                    .saturating_mul(2)
                                    .min(ACCEPT_BACKOFF_MAX);
                                tracing::error!(
                                    %error,
                                    ?kind,
                                    ?os_error,
                                    backoff_ms = u64::try_from(delay.as_millis()).unwrap_or(u64::MAX),
                                    "接受设备 TCP 连接遇到资源或系统瞬态错误，退避后继续监听"
                                );
                                backoff = Some(Box::pin(wait(delay)));
                            }
                        }
                        continue;
                    }
                };
                let Ok(permit) = limit.permits.clone().try_acquire_owned() else {
                    limit.rejected.fetch_add(1, Ordering::Relaxed);
                    continue;
                };
                limit.accepted.fetch_add(1, Ordering::Relaxed);
                let task = handle(socket, remote);
                connections.spawn(async move {
                    task.await;
                    drop(permit);
                });
            }
        }
    }
    drop(listener);
    stop.cancel();
    while let Some(exit) = connections.join_next().await {
        if let Err(error) = exit {
            tracing::warn!(%error, "设备连接任务意外终止");
        }
    }
    Ok(())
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

#[cfg(test)]
mod tests {
    use std::{
        collections::VecDeque,
        io,
        net::{IpAddr, Ipv4Addr},
        sync::Mutex,
    };

    use tokio::sync::Notify;

    use super::*;

    /// 可脚本化的监听替身，用于在不修改进程 ulimit 的前提下确定性注入各类 accept() 错误。
    struct ScriptedListener {
        events: VecDeque<io::Result<(usize, SocketAddr)>>,
        calls: Arc<AtomicU64>,
    }

    impl ScriptedListener {
        fn new(events: Vec<io::Result<(usize, SocketAddr)>>) -> (Self, Arc<AtomicU64>) {
            let calls = Arc::new(AtomicU64::new(0));
            let listener = Self {
                events: events.into(),
                calls: calls.clone(),
            };
            (listener, calls)
        }
    }

    impl AcceptSource for ScriptedListener {
        type Stream = usize;

        async fn accept(&mut self) -> io::Result<(Self::Stream, SocketAddr)> {
            self.calls.fetch_add(1, Ordering::Relaxed);
            match self.events.pop_front() {
                Some(result) => result,
                None => std::future::pending().await,
            }
        }
    }

    fn peer(port: u16) -> SocketAddr {
        SocketAddr::new(IpAddr::V4(Ipv4Addr::LOCALHOST), port)
    }

    #[test]
    fn classify_accept_error_distinguishes_connection_and_resource_errors() {
        for kind in [
            ErrorKind::ConnectionRefused,
            ErrorKind::ConnectionAborted,
            ErrorKind::ConnectionReset,
            ErrorKind::Interrupted,
            ErrorKind::WouldBlock,
            ErrorKind::NetworkDown,
            ErrorKind::NetworkUnreachable,
            ErrorKind::HostUnreachable,
            ErrorKind::TimedOut,
        ] {
            let error = io::Error::new(kind, "transient connection error");
            assert_eq!(
                classify_accept_error(&error),
                AcceptErrorAction::Continue,
                "{kind:?} 应归类为连接级瞬态错误"
            );
        }

        for error in [
            io::Error::new(ErrorKind::OutOfMemory, "enobufs"),
            io::Error::other("emfile"),
            io::Error::from_raw_os_error(24),
        ] {
            assert_eq!(
                classify_accept_error(&error),
                AcceptErrorAction::Backoff,
                "{error:?} 应归类为资源或系统瞬态错误"
            );
        }
    }

    #[tokio::test]
    async fn accept_loop_continues_immediately_on_connection_errors() -> Result<()> {
        let (listener, calls) = ScriptedListener::new(vec![
            Err(io::Error::new(ErrorKind::ConnectionAborted, "aborted")),
            Err(io::Error::new(ErrorKind::ConnectionReset, "reset")),
            Err(io::Error::new(ErrorKind::ConnectionRefused, "refused")),
            Ok((1, peer(40001))),
        ]);
        let limit = Arc::new(ConnectionLimit::new(4));
        let stop = CancellationToken::new();
        let recorded_delays = Arc::new(Mutex::new(Vec::new()));
        let (accepted_tx, mut accepted_rx) = mpsc::channel(4);

        let loop_task = tokio::spawn(accept_loop(
            listener,
            limit.clone(),
            stop.clone(),
            {
                let recorded_delays = recorded_delays.clone();
                move |delay| {
                    recorded_delays
                        .lock()
                        .expect("测试退避记录锁未中毒")
                        .push(delay);
                    async {}
                }
            },
            move |id, _| {
                let accepted_tx = accepted_tx.clone();
                async move {
                    let _ = accepted_tx.send(id).await;
                }
            },
        ));

        let received = timeout(Duration::from_secs(1), accepted_rx.recv())
            .await?
            .expect("后续正常连接应被受理");
        assert_eq!(received, 1);

        stop.cancel();
        loop_task.await??;

        assert!(calls.load(Ordering::Relaxed) >= 4);
        assert!(
            recorded_delays
                .lock()
                .expect("测试退避记录锁未中毒")
                .is_empty(),
            "连接级瞬态错误不应触发退避等待"
        );

        let metrics = limit.metrics();
        assert!(metrics.contains("gateway_tcp_connections_accepted_total 1\n"));
        assert!(metrics.contains("gateway_tcp_accept_errors_total{kind=\"connection\"} 3\n"));
        assert!(metrics.contains("gateway_tcp_accept_errors_total{kind=\"resource\"} 0\n"));
        Ok(())
    }

    #[tokio::test]
    async fn accept_loop_backs_off_exponentially_on_resource_errors_and_resets_after_success()
    -> Result<()> {
        let (listener, _) = ScriptedListener::new(vec![
            Err(io::Error::other("emfile 1")),
            Err(io::Error::new(ErrorKind::OutOfMemory, "enobufs 2")),
            Ok((1, peer(40001))),
            Err(io::Error::other("emfile after recovery")),
            Ok((2, peer(40002))),
        ]);
        let limit = Arc::new(ConnectionLimit::new(4));
        let stop = CancellationToken::new();
        let recorded_delays = Arc::new(Mutex::new(Vec::new()));
        let (accepted_tx, mut accepted_rx) = mpsc::channel(4);

        let loop_task = tokio::spawn(accept_loop(
            listener,
            limit.clone(),
            stop.clone(),
            {
                let recorded_delays = recorded_delays.clone();
                move |delay| {
                    recorded_delays
                        .lock()
                        .expect("测试退避记录锁未中毒")
                        .push(delay);
                    async {}
                }
            },
            move |id, _| {
                let accepted_tx = accepted_tx.clone();
                async move {
                    let _ = accepted_tx.send(id).await;
                }
            },
        ));

        assert_eq!(
            timeout(Duration::from_secs(1), accepted_rx.recv()).await?,
            Some(1)
        );
        assert_eq!(
            timeout(Duration::from_secs(1), accepted_rx.recv()).await?,
            Some(2)
        );

        stop.cancel();
        loop_task.await??;

        assert_eq!(
            *recorded_delays.lock().expect("测试退避记录锁未中毒"),
            vec![
                Duration::from_millis(50),
                Duration::from_millis(100),
                Duration::from_millis(50),
            ],
            "成功受理连接后，下次资源错误退避应重置为初始 50ms"
        );

        let metrics = limit.metrics();
        assert!(metrics.contains("gateway_tcp_connections_accepted_total 2\n"));
        assert!(metrics.contains("gateway_tcp_accept_errors_total{kind=\"connection\"} 0\n"));
        assert!(metrics.contains("gateway_tcp_accept_errors_total{kind=\"resource\"} 3\n"));
        Ok(())
    }

    #[tokio::test]
    async fn accept_loop_caps_backoff_at_max_duration() -> Result<()> {
        let (listener, _) = ScriptedListener::new(vec![
            Err(io::Error::other("emfile 1")),
            Err(io::Error::other("emfile 2")),
            Err(io::Error::other("emfile 3")),
            Err(io::Error::other("emfile 4")),
            Err(io::Error::other("emfile 5")),
            Err(io::Error::other("emfile 6")),
            Err(io::Error::other("emfile 7")),
            Ok((1, peer(40001))),
        ]);
        let limit = Arc::new(ConnectionLimit::new(2));
        let stop = CancellationToken::new();
        let recorded_delays = Arc::new(Mutex::new(Vec::new()));
        let (accepted_tx, mut accepted_rx) = mpsc::channel(2);

        let loop_task = tokio::spawn(accept_loop(
            listener,
            limit,
            stop.clone(),
            {
                let recorded_delays = recorded_delays.clone();
                move |delay| {
                    recorded_delays
                        .lock()
                        .expect("测试退避记录锁未中毒")
                        .push(delay);
                    async {}
                }
            },
            move |id, _| {
                let accepted_tx = accepted_tx.clone();
                async move {
                    let _ = accepted_tx.send(id).await;
                }
            },
        ));

        assert_eq!(
            timeout(Duration::from_secs(1), accepted_rx.recv()).await?,
            Some(1)
        );
        stop.cancel();
        loop_task.await??;

        assert_eq!(
            *recorded_delays.lock().expect("测试退避记录锁未中毒"),
            vec![
                Duration::from_millis(50),
                Duration::from_millis(100),
                Duration::from_millis(200),
                Duration::from_millis(400),
                Duration::from_millis(800),
                Duration::from_millis(1000),
                Duration::from_millis(1000),
            ]
        );
        Ok(())
    }

    #[tokio::test]
    async fn accept_loop_stops_promptly_during_backoff_and_reaps_exited_connections() -> Result<()>
    {
        let (listener, calls) = ScriptedListener::new(vec![
            Ok((1, peer(40001))),
            Err(io::Error::other("emfile")),
            Ok((2, peer(40002))),
        ]);
        let limit = Arc::new(ConnectionLimit::new(2));
        let stop = CancellationToken::new();
        let release_connection = Arc::new(Notify::new());
        let connection_started = Arc::new(Notify::new());
        let backoff_entered = Arc::new(Notify::new());
        let release_backoff = Arc::new(Notify::new());

        let loop_task = tokio::spawn(accept_loop(
            listener,
            limit.clone(),
            stop.clone(),
            {
                let backoff_entered = backoff_entered.clone();
                let release_backoff = release_backoff.clone();
                move |_| {
                    let backoff_entered = backoff_entered.clone();
                    let release_backoff = release_backoff.clone();
                    async move {
                        backoff_entered.notify_one();
                        release_backoff.notified().await;
                    }
                }
            },
            {
                let release_connection = release_connection.clone();
                let connection_started = connection_started.clone();
                move |_, _| {
                    let release_connection = release_connection.clone();
                    let connection_started = connection_started.clone();
                    async move {
                        connection_started.notify_one();
                        release_connection.notified().await;
                    }
                }
            },
        ));

        // 等待首条连接启动且监听循环已进入退避等待态。
        timeout(Duration::from_secs(1), connection_started.notified()).await?;
        timeout(Duration::from_secs(1), backoff_entered.notified()).await?;
        assert_eq!(limit.permits.available_permits(), 1);
        assert_eq!(calls.load(Ordering::Relaxed), 2);

        // 退避未结束时释放已连接任务，确认许可归还且未继续调用 accept()。
        release_connection.notify_one();
        timeout(Duration::from_secs(1), async {
            while limit.permits.available_permits() != 2 {
                tokio::task::yield_now().await;
            }
        })
        .await?;
        assert_eq!(calls.load(Ordering::Relaxed), 2);

        // 退避仍处于阻塞状态时触发停机，监听循环应立即退出而不依赖退避到期。
        stop.cancel();
        timeout(Duration::from_secs(1), loop_task).await???;
        assert_eq!(calls.load(Ordering::Relaxed), 2);
        Ok(())
    }
}
