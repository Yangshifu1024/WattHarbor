//! 充电命令持久化及协议下发。

mod start;
mod stop;

pub use start::{AuthorizedStart, start};
pub use stop::{request as request_stop, retry as retry_stops};

#[derive(Debug, thiserror::Error)]
pub enum CommandError {
    #[error("命令授权或端口占用冲突")]
    Conflict,
    #[error("存储命令失败")]
    Storage(#[from] sqlx::Error),
    #[error("命令依赖调用失败")]
    Dependency(#[from] anyhow::Error),
}
