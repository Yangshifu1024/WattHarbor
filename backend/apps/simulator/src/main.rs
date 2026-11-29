//! 模拟器命令行入口。按协议选择设备驱动，负责退出信号和错误报告。

mod dc589;

use anyhow::{Context, Result};
use clap::{Parser, ValueEnum};

/// 已实现的设备驱动，新增协议时注册相应驱动。
#[derive(Clone, Copy, ValueEnum)]
enum Protocol {
    /// 通过 TCP 接入的 5.8.9 协议。
    Dc589,
}

/// 模拟设备接入 Gateway。
#[derive(Parser)]
#[command(version)]
struct Cli {
    /// 设备协议。
    #[arg(long, value_enum, default_value = "dc589")]
    protocol: Protocol,
    /// 网关的 TCP 地址，格式为主机:端口。
    #[arg(long, default_value = "127.0.0.1:9100")]
    gateway: String,
    /// 收到注册、校时和心跳应答后退出，用于联调验证。
    #[arg(long)]
    once: bool,
    /// DC589 板号、版本和上报参数。
    #[command(flatten)]
    dc589: dc589::Args,
}

/// 启动选择的设备驱动。收到退出信号时释放当前连接，错误由进程写入 stderr。
#[tokio::main(flavor = "current_thread")]
async fn main() -> Result<()> {
    let cli = Cli::parse();
    let driver = match cli.protocol {
        Protocol::Dc589 => dc589::run(&cli.gateway, cli.once, &cli.dc589),
    };
    tokio::select! {
        result = driver => result,
        result = shutdown() => result,
    }
}

/// 等待 Ctrl+C 或 Unix 上的 SIGTERM，以关闭当前设备连接。
async fn shutdown() -> Result<()> {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{SignalKind, signal};
        let mut sigterm = signal(SignalKind::terminate()).context("注册 SIGTERM 失败")?;
        tokio::select! {
            result = tokio::signal::ctrl_c() => result.context("等待退出信号失败"),
            _ = sigterm.recv() => Ok(()),
        }
    }
    #[cfg(not(unix))]
    tokio::signal::ctrl_c().await.context("等待退出信号失败")
}
