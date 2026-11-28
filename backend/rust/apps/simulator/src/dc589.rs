use std::time::Duration;

use anyhow::{Context, Result, ensure};
use clap::value_parser;
use futures_util::{SinkExt, StreamExt};
use protocol_dc589::{
    Codec, DeviceIdentity, Frame, HEARTBEAT_ACK, HEARTBEAT_SETTING, TIME_REPLY, heartbeat_ack,
    heartbeat_setting, heartbeat_setting_reply, idle_heartbeat, register, register_reply,
    time_reply, time_request,
};
use tokio::{
    net::TcpStream,
    time::{Instant, sleep, timeout},
};
use tokio_util::codec::Framed;

/// 连接、注册读取的单次截止时间。
const CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
/// 与 Go 模拟器一致，每帧写入最多等待十秒，超时后丢弃该连接。
const WRITE_TIMEOUT: Duration = Duration::from_secs(10);
/// 普通模式连接结束后等待三秒再注册。
const RECONNECT_DELAY: Duration = Duration::from_secs(3);
/// 一次性联调的总截止时间，现有 Go Gateway 会在注册后立即下发 A6。
const PROBE_TIMEOUT: Duration = Duration::from_secs(20);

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
}

/// 尚未开始充电的模拟板。同一组注册与心跳帧在重连后复用。
struct IdleBoard {
    /// A0 注册帧。
    registration: Frame,
    /// 平台关闭遥测时使用的短 A4。
    heartbeat: Frame,
    /// 平台启用遥测时使用的带空闲端口状态 A4。
    heartbeat_with_ports: Frame,
    /// 收到 A6 前的初始心跳间隔。
    heartbeat_period: Duration,
}

impl IdleBoard {
    /// 预先校验设备配置并生成报文，参数错误时在连接网关前返回。
    fn new(args: &Args) -> Result<Self> {
        let identity = DeviceIdentity {
            board_id: &args.board_id,
            hardware_version: &args.hardware,
            software_id: &args.software_id,
            software_version: args.software_version,
            module_id: &args.module,
            sim: &args.sim,
            signal: args.signal,
        };
        Ok(Self {
            registration: register(&identity)?,
            heartbeat: idle_heartbeat(&identity, None)?,
            heartbeat_with_ports: idle_heartbeat(&identity, Some(args.ports))?,
            heartbeat_period: Duration::from_secs(u64::from(args.heartbeat_seconds)),
        })
    }

    /// 连接地址 `gateway`，注册后处理校时、心跳配置和心跳应答。
    /// `once` 等到校时和心跳均获确认后返回成功，否则持续到断开或取消。
    async fn connect(&self, gateway: &str, once: bool) -> Result<()> {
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
        println!("DC589 已注册，平台时间 {}", reply.server_time);
        send(&mut wire, time_request()).await?;

        let mut period = self.heartbeat_period;
        let mut heartbeat = &self.heartbeat;
        let mut unacknowledged = 0;
        let mut confirmed_heartbeat = false;
        let mut synchronized_time = false;
        let next_heartbeat = sleep(period);
        tokio::pin!(next_heartbeat);

        loop {
            tokio::select! {
                frame = receive(&mut wire) => {
                    let frame = frame?;
                    match frame.command {
                        HEARTBEAT_SETTING => {
                            let setting = heartbeat_setting(&frame)?;
                            send(&mut wire, heartbeat_setting_reply(frame.session, &setting)).await?;
                            if setting.seconds != 0 {
                                period = Duration::from_secs(u64::from(setting.seconds));
                                heartbeat = if setting.port_status { &self.heartbeat_with_ports } else { &self.heartbeat };
                                // 新周期生效后立即上报，使网关得到首份端口状态。
                                next_heartbeat.as_mut().reset(Instant::now());
                            }
                        }
                        HEARTBEAT_ACK => {
                            // A4 使用零会话号，A5 必须回显该会话号。只有已发心跳才能完成联调。
                            ensure!(frame.session == heartbeat.session, "A5 会话号不匹配");
                            heartbeat_ack(&frame)?;
                            confirmed_heartbeat |= unacknowledged > 0;
                            unacknowledged = 0;
                        }
                        TIME_REPLY => {
                            ensure!(frame.session == [0; 6], "A9 会话号不匹配");
                            time_reply(&frame)?;
                            synchronized_time = true;
                        }
                        // 当前接入驱动只处理注册、心跳和校时，不对业务命令返回虚构成功。
                        _ => {}
                    }
                }
                _ = &mut next_heartbeat => {
                    ensure!(unacknowledged < 3, "连续三次心跳未确认");
                    send(&mut wire, heartbeat.clone()).await?;
                    unacknowledged += 1;
                    next_heartbeat.as_mut().reset(Instant::now() + period);
                }
            }
            if once && confirmed_heartbeat && synchronized_time {
                println!("DC589 注册、校时和心跳确认通过");
                return Ok(());
            }
        }
    }
}

/// 运行空闲设备接入流程。一次性联调按结果退出，常驻运行在断开后重连。
pub async fn run(gateway: &str, once: bool, args: &Args) -> Result<()> {
    let board = IdleBoard::new(args)?;
    if once {
        return timeout(PROBE_TIMEOUT, board.connect(gateway, true))
            .await
            .context("等待注册、校时和心跳确认超时")?;
    }
    while let Err(error) = board.connect(gateway, false).await {
        eprintln!("DC589 连接结束，三秒后重连：{error:#}");
        sleep(RECONNECT_DELAY).await;
    }
    Ok(())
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
