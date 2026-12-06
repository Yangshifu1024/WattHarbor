use std::{collections::VecDeque, future::pending, path::PathBuf, time::Duration};

use anyhow::{Context, Result, ensure};
use clap::value_parser;
use futures_util::{SinkExt, StreamExt};
use protocol_dc589::LOCAL_START_ACK;
use protocol_dc589::{ALL_PORTS_QUERY, SINGLE_PORT_QUERY, all_ports_reply};
use protocol_dc589::{
    CARD_BALANCE_REPLY, CARD_DENIED, CHARGE_END_ACK, Codec, FAULT_ACK, Frame, HEARTBEAT_ACK,
    HEARTBEAT_SETTING, POWER_CONTROL, Parameters, READ_CONFIG, SET_CONFIG, START_CHARGE,
    STOP_CHARGE, TIME_REPLY, card_balance_query, card_status_reply, card_swipe, config_ack,
    config_report, config_request, fault_report, heartbeat_ack, heartbeat_setting,
    heartbeat_setting_reply, idle_heartbeat, port_heartbeats_with_telemetry, power_control_reply,
    reboot_requested, register, register_reply, time_reply, time_request,
};
use time::OffsetDateTime;
use tokio::{
    net::TcpStream,
    sync::mpsc,
    time::{Instant, MissedTickBehavior, interval, sleep, timeout},
};
use tokio_util::codec::Framed;

mod cards;
mod charging;
mod control;
mod health;
mod settings;
mod terminal;
use cards::Cards;
use charging::state::{Identity, SaveError, SavedBoard, StateFile};
use charging::{Charging, LocalStart, Scenario};
use control::{Event, Request, TerminalStatus};
use health::Health;
use settings::Settings;

/// 连接、注册读取的单次截止时间。
const CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
/// 与 Go 模拟器一致，每帧写入最多等待十秒，超时后丢弃该连接。
const WRITE_TIMEOUT: Duration = Duration::from_secs(10);
/// 一次性联调的总截止时间，现有 Go Gateway 会在注册后立即下发 A6。
const PROBE_TIMEOUT: Duration = Duration::from_secs(20);
/// 等待 BC 或 C1 超时则重新建立会话并重发原报告。
const REPORT_ACK_TIMEOUT: Duration = Duration::from_secs(15);

/// DC589 模拟板使用的命令行参数。默认值与现有开发设备一致。
#[derive(clap::Args)]
pub struct Args {
    /// 后台已开通设备的 16 位十进制板号。
    #[arg(long, default_value = "5348240514082652")]
    board_id: String,
    /// 八字节硬件版本。
    #[arg(long, default_value = "SH10HP01")]
    hardware: String,
    /// 八字节软件标识。
    #[arg(long, default_value = "DC589SW1")]
    software_id: String,
    /// 软件版本号，范围 0 至 65535。
    #[arg(long, default_value_t = 107)]
    software_version: u16,
    /// 16 字符的通信模块编号。
    #[arg(long, default_value = "1234567812345678")]
    module: String,
    /// 20 字符的 SIM 编号。
    #[arg(long, default_value = "89860000000000000001")]
    sim: String,
    /// 设备信号值，范围 0 至 255。
    #[arg(long, default_value_t = 4)]
    signal: u8,
    /// 空闲端口数，范围 1 至 20，须与开通配置一致。
    #[arg(long, default_value_t = 2, value_parser = value_parser!(u8).range(1..=20))]
    ports: u8,
    /// 首次心跳间隔，单位秒，收到平台 A6 时更新。
    #[arg(long, default_value_t = 60, value_parser = value_parser!(u16).range(1..))]
    heartbeat_seconds: u16,
    /// 充电场景。
    #[arg(long, value_enum, default_value = "by-energy")]
    scenario: Scenario,
    /// 重连前等待秒数。reconnect 场景也以此值决定何时主动断开。
    #[arg(long, default_value_t = 3, value_parser = value_parser!(u16).range(1..))]
    reconnect_after_seconds: u16,
    /// fault 场景起充后等待多少秒再上报故障。
    #[arg(long, default_value_t = 5, value_parser = value_parser!(u16).range(1..))]
    fault_after_seconds: u16,
    /// 固定充电功率，单位 0.1 W。
    #[arg(long, default_value_t = 1500, value_parser = value_parser!(u16).range(1..))]
    power: u16,
    /// 本地控制的环回地址，空字符串关闭，`--once` 模式无需监听。
    #[arg(long, default_value = "127.0.0.1:9190")]
    control: String,
    /// 在终端显示设备状态及操作菜单。
    #[arg(long, conflicts_with = "once")]
    tui: bool,
    /// Rust 状态文件，用于恢复设备、活动订单和待确认的结束及故障帧。
    #[arg(long)]
    state_file: Option<PathBuf>,
    /// 从旧 Go 模拟器状态导入，新 Rust 状态文件已有内容时优先恢复该文件。
    #[arg(long, requires = "state_file")]
    import_go_state: Option<PathBuf>,
}

/// 设备循环应用本地操作后需要的线上动作。
enum ControlEffect {
    /// 仅返回状态或输入错误。
    None,
    /// 持久化的物理状态已变化。真表示有自然结束帧需要发送。
    Changed { finished: bool },
    /// 用户要求立即发送扩展心跳。
    Heartbeat,
    /// 本地启动已保存，设备应发送 B4 并刷新心跳。
    StartedLocal,
    /// 模拟断线，当前会话应结束并进入重连等待。
    Disconnect,
    /// 模拟复位，保存订单结束结果后离开当前连接。
    Restart,
    /// 保存本地状态，等待后续线上命令。
    Persist,
    /// 单次发送本地请求。刷卡先持久化贴卡状态。
    SendFrame { frame: Frame, persist: bool },
}

/// 模拟板的配置和充电状态，在 TCP 重连间保留。
struct Board {
    /// 用于编码带动态端口读数的 A4。
    identity: Identity,
    /// A0 注册帧。
    registration: Frame,
    /// 平台关闭遥测时使用的短 A4。
    heartbeat: Frame,
    /// 收到 A6 前的初始心跳间隔。
    heartbeat_period: Duration,
    /// 终端接管标准输出时停止会话日志。
    tui: bool,
    /// 仅在 TUI 模式保存的最近会话事件。
    log: VecDeque<String>,
    /// 最近一次平台校时和配对的单调时钟。
    clock: Option<(OffsetDateTime, Instant)>,
    /// 退避及主动断开的等待时间。
    reconnect_after: Duration,
    /// 起充至故障场景生效的时长。
    fault_after: Duration,
    /// 活动充电和待确认 BB。
    charging: Charging,
    /// 整机传感器和待确认 C0。
    health: Health,
    /// 设备本地扣费与最新卡应答。
    cards: Cards,
    /// 五档参数表和移除检测功率配置。
    settings: Settings,
    /// 启用状态文件时持有独占锁，直到当前进程和最后一次写入均退出。
    state_file: Option<StateFile>,
}

impl Board {
    /// 预先校验设备配置并生成报文，参数错误时在连接网关前返回。
    fn new(args: &Args, once: bool) -> Result<Self> {
        let mut identity = Identity {
            board_id: args.board_id.clone(),
            hardware_version: args.hardware.clone(),
            software_id: args.software_id.clone(),
            software_version: args.software_version,
            module_id: args.module.clone(),
            sim: args.sim.clone(),
            signal: args.signal,
        };
        let mut charging = Charging::new(args.ports, args.power, args.scenario);
        let state_file = if once {
            None
        } else {
            args.state_file
                .as_deref()
                .map(StateFile::open)
                .transpose()?
        };
        let mut health = Health::default();
        let mut cards = Cards::default();
        let mut settings = Settings::default();
        if let Some(file) = &state_file
            && let Some(saved) = file.load(args.import_go_state.as_deref())?
        {
            (identity, health, cards, settings) = saved.restore(
                &args.board_id,
                &mut charging,
                Instant::now(),
                time::OffsetDateTime::now_utc(),
            )?;
        }
        Ok(Self {
            registration: register(&identity.wire())?,
            heartbeat: idle_heartbeat(&identity.wire(), None)?,
            identity,
            heartbeat_period: Duration::from_secs(u64::from(args.heartbeat_seconds)),
            tui: args.tui,
            log: VecDeque::new(),
            clock: None,
            reconnect_after: Duration::from_secs(u64::from(args.reconnect_after_seconds)),
            fault_after: Duration::from_secs(u64::from(args.fault_after_seconds)),
            charging,
            health,
            cards,
            settings,
            state_file,
        })
    }

    /// 连接 `gateway` 并处理接入及充电。`once` 仅验证接入，收到校时和心跳应答后退出。
    async fn connect(
        &mut self,
        gateway: &str,
        once: bool,
        input: &mut mpsc::Receiver<Request>,
    ) -> Result<()> {
        let stream = timeout(CONNECT_TIMEOUT, TcpStream::connect(gateway))
            .await
            .context("连接网关超时")?
            .context("连接网关失败")?;
        let mut wire = Framed::new(stream, Codec);
        send(&mut wire, self.registration.clone()).await?;
        let response = timeout(CONNECT_TIMEOUT, receive(&mut wire))
            .await
            .context("注册应答超时")??;
        let reply = register_reply(&response)?;
        ensure!(reply.status == 0, "网关拒绝注册，状态码 {}", reply.status);
        let server_time = reply.server_time.context("在线注册应答缺少平台时间")?;
        self.clock = Some((server_time, Instant::now()));
        if !self.tui {
            println!("DC589 已注册，平台时间 {server_time}");
        } else {
            self.log_event(format!("已注册 · 平台时间 {server_time}"));
        }
        send(&mut wire, time_request()).await?;
        if !once && self.charging.scenario == Scenario::Silent {
            while let Some(request) = input.recv().await {
                match self
                    .control(request, None, true, self.heartbeat_period)
                    .await?
                {
                    ControlEffect::Disconnect | ControlEffect::Restart => {
                        anyhow::bail!("主动结束静默会话")
                    }
                    _ => {}
                }
            }
            return Ok(());
        }
        if self.advance_orders(Instant::now())? {
            self.checkpoint().await?;
        }
        for pending in self.charging.pending.values_mut() {
            pending.sent_at = None;
        }
        for pending in self.charging.pending_start.values_mut() {
            pending.sent_at = None;
        }
        for queue in self.health.faults.queues.values_mut() {
            queue.sent_at = None;
        }
        self.send_fault_reports(&mut wire).await?;
        self.send_local_reports(&mut wire, false).await?;
        self.send_end_reports(&mut wire).await?;

        let mut period = self.heartbeat_period;
        let mut port_status = false;
        let mut force_port_status = false;
        let mut unacknowledged = 0;
        let mut confirmed_heartbeat = false;
        let mut synchronized_time = false;
        let next_heartbeat = sleep(period);
        tokio::pin!(next_heartbeat);
        let mut meter = interval(Duration::from_secs(1));
        meter.set_missed_tick_behavior(MissedTickBehavior::Skip);
        let reconnect = sleep(self.reconnect_after);
        tokio::pin!(reconnect);

        loop {
            let mut ports_changed = false;
            tokio::select! {
                _ = &mut reconnect, if !once && self.charging.scenario == Scenario::Reconnect => {
                    anyhow::bail!("重连场景主动断开设备连接");
                }
                frame = receive(&mut wire) => {
                    let frame = frame?;
                    match frame.command {
                        _ if !once && reboot_requested(&frame) => {
                            self.log_event("收到平台复位指令".to_owned());
                            self.charging.restart(Instant::now())?;
                            self.checkpoint().await?;
                            self.send_end_reports(&mut wire).await?;
                            anyhow::bail!("收到 A2 复位，关闭当前连接");
                        }
                        ALL_PORTS_QUERY if !once => {
                            let (states, meters) = self.charging.telemetry(Instant::now());
                            for reply in all_ports_reply(&frame, self.health.sensors.telemetry(), &states, &meters)? {
                                send(&mut wire, reply).await?;
                            }
                        }
                        SINGLE_PORT_QUERY if !once => {
                            if let [port] = frame.data.as_slice() {
                                let reply = self.charging.port_report(frame.session, *port, Instant::now(), self.cards.debit_tenths)?;
                                send(&mut wire, reply).await?;
                            }
                        }
                        HEARTBEAT_SETTING => {
                            let setting = heartbeat_setting(&frame)?;
                            send(&mut wire, heartbeat_setting_reply(frame.session, &setting)).await?;
                            if setting.seconds != 0 {
                                period = Duration::from_secs(u64::from(setting.seconds));
                                port_status = setting.port_status;
                                // 新周期生效后立即上报，使网关得到首份端口状态。
                                next_heartbeat.as_mut().reset(Instant::now());
                            }
                        }
                        HEARTBEAT_ACK => {
                            // A4 使用零会话号，A5 必须回显该会话号。只有已发心跳才能完成联调。
                            ensure!(frame.session == [0; 6], "A5 会话号不匹配");
                            heartbeat_ack(&frame)?;
                            confirmed_heartbeat |= unacknowledged > 0;
                            unacknowledged = 0;
                        }
                        TIME_REPLY => {
                            ensure!(frame.session == [0; 6], "A9 会话号不匹配");
                            self.clock = Some((time_reply(&frame)?, Instant::now()));
                            synchronized_time = true;
                            self.log_event("已采用平台校时".to_owned());
                        }
                        START_CHARGE if !once => {
                            let now = Instant::now();
                            let at = self.device_time(now);
                            let (reply, changed) = self.charging.start(&frame, now, at);
                            if changed {
                                // 断电后重发 B7 时必须能找到这次授权，再回复 B8。
                                self.checkpoint().await?;
                                self.log_event(format!("端口 {} 已启动", reply.data[1]));
                            }
                            send(&mut wire, reply).await?;
                            ports_changed = changed;
                        }
                        STOP_CHARGE if !once => {
                            let (reply, changed) = self.charging.stop(&frame, Instant::now())?;
                            if changed {
                                // 把结束状态及原始 BB 一并保存，再发送 BA 和 BB。
                                self.checkpoint().await?;
                                self.log_event(format!("端口 {} 已停机", reply.data[1]));
                            }
                            send(&mut wire, reply).await?;
                            ports_changed = changed;
                        }
                        CHARGE_END_ACK if self.charging.acknowledge(&frame) => {
                            self.checkpoint().await?;
                        }
                        LOCAL_START_ACK if self.charging.acknowledge_local(&frame) => {
                            self.checkpoint().await?;
                        }
                        FAULT_ACK if self.health.faults.acknowledge(&frame) => {
                            self.checkpoint().await?;
                            self.send_fault_reports(&mut wire).await?;
                            // 重发历史告警后再上报当前读数，使平台能看到已清除的故障。
                            force_port_status = true;
                            next_heartbeat.as_mut().reset(Instant::now());
                        }
                        CARD_DENIED | CARD_BALANCE_REPLY if !once => {
                            if let Ok(reply) = card_status_reply(&frame) {
                                self.cards.record(reply);
                                self.checkpoint().await?;
                            }
                        }
                        SET_CONFIG if !once => {
                            let code = match Parameters::decode(&frame.data) {
                                Ok(parameters) => {
                                    ports_changed = self.apply_settings(Settings { parameters, ..self.settings }, Instant::now())?;
                                    self.checkpoint().await?;
                                    0
                                }
                                Err(rejected) => rejected.0,
                            };
                            send(&mut wire, config_ack(frame.session, code)).await?;
                        }
                        READ_CONFIG if !once => {
                            if let Some(report) = config_report(&frame, &self.settings.parameters) {
                                send(&mut wire, report).await?;
                            }
                        }
                        POWER_CONTROL if !once => {
                            let (reply, setting) = power_control_reply(&frame, self.settings.remove_power_deciwatts)?;
                            if let Some(value) = setting {
                                ports_changed = self.apply_settings(Settings { remove_power_deciwatts: value, ..self.settings }, Instant::now())?;
                                self.checkpoint().await?;
                            }
                            send(&mut wire, reply).await?;
                        }
                        _ => {}
                    }
                }
                _ = &mut next_heartbeat => {
                    ensure!(unacknowledged < 3, "连续三次心跳未确认");
                    if port_status || force_port_status {
                        let (states, meters) = self.charging.telemetry(Instant::now());
                        for heartbeat in port_heartbeats_with_telemetry(&self.identity.wire(), self.health.sensors.telemetry(), &states, &meters)? {
                            send(&mut wire, heartbeat).await?;
                        }
                        force_port_status = false;
                    } else {
                        send(&mut wire, self.heartbeat.clone()).await?;
                    }
                    unacknowledged += 1;
                    self.send_local_reports(&mut wire, true).await?;
                    next_heartbeat.as_mut().reset(Instant::now() + period);
                }
                _ = meter.tick(), if !once => {
                    let now = Instant::now();
                    let end_ack_timeout = self.charging.pending.values().any(|end| {
                        end.sent_at.is_some_and(|sent| now.duration_since(sent) >= REPORT_ACK_TIMEOUT)
                    });
                    ensure!(!end_ack_timeout, "结束上报等待 BC 超时");
                    ensure!(!self.health.faults.timed_out(now, REPORT_ACK_TIMEOUT), "故障上报等待 C1 超时");
                    ports_changed = self.advance_orders(now)?;
                    let bands = self.charging.update_bands(now)?;
                    if ports_changed || self.charging.is_charging() {
                        self.checkpoint().await?;
                    }
                    self.send_fault_reports(&mut wire).await?;
                    for frame in bands {
                        send(&mut wire, frame).await?;
                    }
                }
                Some(request) = input.recv(), if !once => {
                    match self.control(request, Some(&mut wire), true, period).await? {
                        ControlEffect::Changed { finished } => {
                            self.send_fault_reports(&mut wire).await?;
                            ports_changed = finished;
                            force_port_status = true;
                            next_heartbeat.as_mut().reset(Instant::now());
                        }
                        ControlEffect::Heartbeat => {
                            force_port_status = true;
                            next_heartbeat.as_mut().reset(Instant::now());
                        }
                        ControlEffect::StartedLocal => {
                            self.send_local_reports(&mut wire, false).await?;
                            period = Duration::from_secs(15);
                            force_port_status = true;
                            next_heartbeat.as_mut().reset(Instant::now());
                        }
                        ControlEffect::Disconnect => anyhow::bail!("控制端主动断开设备连接"),
                        ControlEffect::Restart => {
                            self.send_end_reports(&mut wire).await?;
                            anyhow::bail!("控制端复位，关闭当前连接");
                        }
                        ControlEffect::None | ControlEffect::Persist => {}
                        ControlEffect::SendFrame { .. } => unreachable!("请求已由本地控制发送"),
                    }
                }
            }
            if ports_changed {
                // 先发稳定 BB，再主动报告新的端口状态和相应心跳周期。
                self.send_end_reports(&mut wire).await?;
                period = Duration::from_secs(if self.charging.is_charging() { 15 } else { 60 });
                next_heartbeat.as_mut().reset(Instant::now());
            }
            if once && confirmed_heartbeat && synchronized_time {
                println!("DC589 注册、校时和心跳确认通过");
                return Ok(());
            }
        }
    }

    /// 按设备循环当前的在线状态与心跳间隔处理本地请求。已超时的排队请求跳过。
    async fn control(
        &mut self,
        request: Request,
        wire: Option<&mut Framed<TcpStream, Codec>>,
        online: bool,
        period: Duration,
    ) -> Result<ControlEffect> {
        if request.reply.is_closed() {
            return Ok(ControlEffect::None);
        }
        let can_send = wire.is_some();
        let now = Instant::now();
        let effect = match request.event {
            Event::State => Ok(ControlEffect::None),
            Event::LocalStart {
                port,
                consumer,
                card,
                quantity,
            } => {
                let at = self.device_time(now);
                self.charging
                    .start_local(
                        LocalStart {
                            port,
                            consumer,
                            card,
                            quantity,
                        },
                        now,
                        at,
                        &self.settings,
                    )
                    .map(|()| ControlEffect::StartedLocal)
            }
            Event::Heartbeat if can_send => Ok(ControlEffect::Heartbeat),
            Event::RequestTime if can_send => Ok(ControlEffect::SendFrame {
                frame: time_request(),
                persist: false,
            }),
            Event::Disconnect if online => Ok(ControlEffect::Disconnect),
            Event::Restart if online => {
                self.charging.restart(now)?;
                Ok(ControlEffect::Restart)
            }
            Event::Heartbeat | Event::RequestTime | Event::Disconnect | Event::Restart => {
                Err("设备当前无法执行该操作".to_owned())
            }
            Event::Power {
                port,
                power_deciwatts,
            } => self
                .charging
                .update_port(port, now, |state| state.power_deciwatts = power_deciwatts)
                .map(|finished| ControlEffect::Changed { finished }),
            Event::Plug { port } | Event::Unplug { port } => {
                let connected = matches!(request.event, Event::Plug { .. });
                self.charging
                    .update_port(port, now, |state| state.connected = connected)
                    .map(|finished| ControlEffect::Changed { finished })
            }
            Event::Fault { port, code } if matches!(code, 0 | 3 | 4) => self
                .charging
                .update_port(port, now, |state| state.fault = code)
                .and_then(|finished| {
                    self.queue_fault(port, code)?;
                    Ok(ControlEffect::Changed { finished })
                }),
            Event::Fault { .. } => Err("端口故障码必须为 0、3 或 4".to_owned()),
            Event::Temperature { temperature_c } if (-50..=205).contains(&temperature_c) => {
                self.health.sensors.temperature_c = temperature_c;
                // 清除故障不发 C0，只由后续 A4 的高温位为 0 表示恢复。
                let code = self.health.sensors.temperature_fault_code();
                self.queue_fault(0xff, code)
                    .map(|()| ControlEffect::Changed { finished: false })
            }
            Event::Temperature { .. } => Err("温度必须为 -50 至 205 °C".to_owned()),
            Event::Voltage { voltage_v } => {
                self.health.sensors.voltage_v = voltage_v;
                Ok(ControlEffect::Changed { finished: false })
            }
            Event::Smoke { code } => {
                self.health.sensors.smoke = code != 0;
                self.queue_fault(0xff, if code != 0 { 0xbb } else { 0 })
                    .map(|()| ControlEffect::Changed { finished: false })
            }
            Event::Card { port, card } => self.place_card(port, card, can_send),
            Event::RemoveCard { port } => self.charging.present_card_mut(port).map(|present| {
                if std::mem::take(present) == 0 {
                    ControlEffect::None
                } else {
                    ControlEffect::Persist
                }
            }),
            Event::Balance { card } if can_send => card_balance_query(card)
                .map(|frame| ControlEffect::SendFrame {
                    frame,
                    persist: false,
                })
                .map_err(|error| error.to_string()),
            Event::Balance { .. } => Err("设备尚未连接".to_owned()),
            Event::Config { config } => match Parameters::from_table(config) {
                Ok(parameters) => {
                    let finished = self.apply_settings(
                        Settings {
                            parameters,
                            ..self.settings
                        },
                        now,
                    )?;
                    Ok(if finished {
                        ControlEffect::Changed { finished }
                    } else {
                        ControlEffect::Persist
                    })
                }
                Err(error) => Err(error.to_string()),
            },
            Event::RequestConfig if can_send => Ok(ControlEffect::SendFrame {
                frame: config_request(),
                persist: false,
            }),
            Event::RequestConfig => Err("设备尚未连接".to_owned()),
        };
        Ok(match effect {
            Ok(effect) => {
                if matches!(
                    effect,
                    ControlEffect::Changed { .. }
                        | ControlEffect::Persist
                        | ControlEffect::Restart
                        | ControlEffect::StartedLocal
                        | ControlEffect::SendFrame { persist: true, .. }
                ) {
                    self.checkpoint().await?;
                }
                let effect = match effect {
                    ControlEffect::SendFrame { frame, .. } => {
                        let wire = wire.context("发送设备请求需要已注册连接")?;
                        if let Err(error) = send(wire, frame).await {
                            let _ = request
                                .reply
                                .send(Err("设备请求发送失败，结果未知".to_owned()));
                            return Err(error);
                        }
                        ControlEffect::None
                    }
                    effect => effect,
                };
                let mut snapshot = self.charging.snapshot(
                    online && !matches!(effect, ControlEffect::Disconnect | ControlEffect::Restart),
                    period,
                    now,
                    self.health.sensors,
                    &self.cards,
                    &self.settings,
                );
                if self.tui {
                    snapshot.terminal = TerminalStatus {
                        board_id: self.identity.board_id.clone(),
                        starts: self.charging.pending_start.len(),
                        ends: self.charging.pending.len(),
                        faults: self
                            .health
                            .faults
                            .queues
                            .values()
                            .map(|queue| queue.frames.len())
                            .sum(),
                        log: self.log.iter().cloned().collect(),
                    };
                }
                let _ = request.reply.send(Ok(snapshot));
                effect
            }
            Err(error) => {
                let _ = request.reply.send(Err(error));
                ControlEffect::None
            }
        })
    }

    /// 终端只保留最近 200 条会话事件。
    fn log_event(&mut self, message: String) {
        if self.tui {
            if self.log.len() == 200 {
                self.log.pop_front();
            }
            self.log.push_back(message);
        }
    }

    /// 将当前读数转换为秒精度的设备时钟。首次联网前使用系统时间。
    fn device_time(&self, now: Instant) -> OffsetDateTime {
        if let Some((at, synced)) = self.clock {
            at + time::Duration::seconds(now.saturating_duration_since(synced).as_secs() as i64)
        } else {
            let at = OffsetDateTime::now_utc();
            at - time::Duration::nanoseconds(i64::from(at.nanosecond()))
        }
    }

    /// 推进到期订单。故障场景把 C0 与原因码 3 的 BB 一起纳入下一份检查点。
    fn advance_orders(&mut self, now: Instant) -> Result<bool> {
        let mut finished = self.charging.complete_due(now)?;
        if self.charging.scenario == Scenario::Fault {
            let ports = self.charging.inject_faults(now, self.fault_after)?;
            finished |= !ports.is_empty();
            for port in ports {
                self.queue_fault(port, 0x35).map_err(anyhow::Error::msg)?;
            }
        }
        Ok(finished)
    }

    /// 更新板参数，保留旧参数下已到期的停机结果。
    fn apply_settings(&mut self, settings: Settings, now: Instant) -> Result<bool> {
        let finished = self.charging.configure(&settings, now)?;
        self.settings = settings;
        self.settings
            .apply(&mut self.health.sensors, &mut self.cards);
        Ok(finished)
    }

    /// 同一卡持续贴住只触发一次。B6 可能触发扣款，记录贴卡后只尝试发送一次。
    fn place_card(&mut self, port: u8, card: u32, online: bool) -> Result<ControlEffect, String> {
        let frame =
            card_swipe(port, card, self.cards.debit_tenths).map_err(|error| error.to_string())?;
        let present = self.charging.present_card_mut(port)?;
        if *present == card {
            return Ok(ControlEffect::None);
        }
        if *present != 0 {
            return Err("请先移走当前卡片".to_owned());
        }
        if !online {
            return Err("设备尚未连接".to_owned());
        }
        *present = card;
        Ok(ControlEffect::SendFrame {
            frame,
            persist: true,
        })
    }

    /// 将触发时刻的温度和电压冻结在 C0。清除故障只通过下一条 A4 通知。
    fn queue_fault(&mut self, port: u8, code: u8) -> Result<(), String> {
        if code != 0 {
            let sensors = self.health.sensors;
            let frame = fault_report(port, code, sensors.temperature_c, sensors.voltage_v)
                .map_err(|error| error.to_string())?;
            self.health
                .faults
                .push(frame)
                .map_err(|error| error.to_string())?;
        }
        Ok(())
    }

    /// 生成并写入当前状态。无状态文件配置时直接返回。
    async fn checkpoint(&self) -> Result<()> {
        if let Some(file) = &self.state_file {
            let snapshot = SavedBoard::capture(
                &self.identity,
                &self.charging,
                &self.health,
                &self.cards,
                &self.settings,
                Instant::now(),
                time::OffsetDateTime::now_utc(),
            )?;
            file.save(snapshot).await?;
        }
        Ok(())
    }

    /// 持续连接网关，退避期间继续处理状态查询和物理端口操作。
    async fn recover(&mut self, gateway: &str, input: &mut mpsc::Receiver<Request>) -> Result<()> {
        while let Err(error) = self.connect(gateway, false, input).await {
            if error.is::<SaveError>() {
                return Err(error);
            }
            if !self.tui {
                eprintln!(
                    "DC589 连接结束，{} 秒后重连：{error:#}",
                    self.reconnect_after.as_secs()
                );
            } else {
                self.log_event(format!(
                    "{} 秒后重连 · {error:#}",
                    self.reconnect_after.as_secs()
                ));
            }
            let delay = sleep(self.reconnect_after);
            tokio::pin!(delay);
            let mut meter = interval(Duration::from_secs(1));
            meter.set_missed_tick_behavior(MissedTickBehavior::Skip);
            loop {
                tokio::select! {
                    _ = &mut delay => break,
                    Some(request) = input.recv() => {
                        self.control(request, None, false, self.heartbeat_period).await?;
                    }
                    _ = meter.tick(), if self.state_file.is_some() && self.charging.is_charging() => {
                        self.advance_orders(Instant::now())?;
                        self.checkpoint().await?;
                    }
                }
            }
        }
        Ok(())
    }

    /// 发送当前 TCP 会话尚未发送的 BB。等待匹配端口的 BC 期间保留原始字节。
    async fn send_end_reports(&mut self, wire: &mut Framed<TcpStream, Codec>) -> Result<()> {
        for pending in self.charging.pending.values_mut() {
            if pending.sent_at.is_none() {
                send(wire, pending.frame.clone()).await?;
                pending.sent_at = Some(Instant::now());
            }
        }
        Ok(())
    }

    /// 每次连接及心跳重试待确认 B4。本地启动立即发送尚未投递的一条。
    async fn send_local_reports(
        &mut self,
        wire: &mut Framed<TcpStream, Codec>,
        retry: bool,
    ) -> Result<()> {
        for report in self.charging.pending_start.values_mut() {
            if report
                .sent_at
                .is_none_or(|sent| retry && sent.elapsed() >= REPORT_ACK_TIMEOUT)
            {
                send(wire, report.frame.clone()).await?;
                report.sent_at = Some(Instant::now());
            }
        }
        Ok(())
    }

    /// 每个报告端口仅发送队首。后续 C1 确认落盘后才允许发送下一条。
    async fn send_fault_reports(&mut self, wire: &mut Framed<TcpStream, Codec>) -> Result<()> {
        for queue in self.health.faults.queues.values_mut() {
            if queue.sent_at.is_none()
                && let Some(frame) = queue.frames.front()
            {
                send(wire, frame.clone()).await?;
                queue.sent_at = Some(Instant::now());
            }
        }
        Ok(())
    }
}

/// 运行设备接入及充电模拟。一次性联调按结果退出，常驻运行在断开后重连。
pub async fn run(gateway: &str, once: bool, args: &Args) -> Result<()> {
    let mut board = Board::new(args, once)?;
    let (tx, mut rx) = mpsc::channel(16);
    if once {
        return timeout(PROBE_TIMEOUT, board.connect(gateway, true, &mut rx))
            .await
            .context("等待注册、校时和心跳确认超时")?;
    }
    let listener = if args.control.is_empty() {
        None
    } else {
        Some(control::bind(&args.control).await?)
    };
    board.checkpoint().await?;
    if !args.tui
        && let Some(listener) = &listener
    {
        println!("DC589 控制接口监听 {}", listener.local_addr()?);
    }
    tokio::select! {
        result = board.recover(gateway, &mut rx) => result,
        result = async {
            match listener {
                Some(listener) => control::serve(listener, tx.clone()).await,
                None => pending().await,
            }
        } => result,
        result = async {
            if args.tui { terminal::run(tx.clone()).await } else { pending().await }
        } => result,
    }
}

/// 读取并校验一帧。对端结束字节流时返回断开错误。
async fn receive(wire: &mut Framed<TcpStream, Codec>) -> Result<Frame> {
    wire.next()
        .await
        .context("网关已断开")?
        .context("读取 DC589 帧失败")
}

/// 发送并刷出一帧。超时后调用方退出会话，避免复用带部分写入的连接。
async fn send(wire: &mut Framed<TcpStream, Codec>, frame: Frame) -> Result<()> {
    timeout(WRITE_TIMEOUT, wire.send(frame))
        .await
        .context("发送 DC589 帧超时")?
        .context("发送 DC589 帧失败")
}
