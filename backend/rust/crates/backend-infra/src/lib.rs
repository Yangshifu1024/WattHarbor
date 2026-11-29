//! 后端进程共用的基础设施与 HTTP 契约。

pub mod diagnostics;
pub mod http;
pub mod metrics;
pub mod mysql;
pub mod outbox;
pub mod redis_stream;
pub mod service_client;
