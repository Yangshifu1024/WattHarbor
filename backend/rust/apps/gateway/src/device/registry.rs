//! 连接替换、每板串行操作和有界写队列。

use std::{
    collections::HashMap,
    sync::{Arc, Mutex, Weak},
    time::Duration,
};

use anyhow::{Context, Result};
use protocol_dc589::Frame;
use tokio::{
    sync::{OwnedMutexGuard, mpsc, oneshot},
    time::timeout,
};
use tokio_util::{sync::CancellationToken, task::TaskTracker};

const WRITE_QUEUE_SIZE: usize = 16;
const SEND_DEADLINE: Duration = Duration::from_secs(5);

/// 会话注册与设备操作从不同任务访问，短同步锁保护映射。
#[derive(Default)]
pub struct Registry {
    sessions: Mutex<HashMap<String, Active>>,
    operations: Mutex<HashMap<String, Weak<tokio::sync::Mutex<()>>>>,
    /// 跟踪已受理的内部命令。HTTP 客户端离开时，仍需持久化发送结果。
    pub tasks: TaskTracker,
}

struct Active {
    id: [u8; 6],
    cancelled: CancellationToken,
    send: mpsc::Sender<Transmission>,
}

/// 始终由设备连接任务在 TCP 写入完成后返回结果。
pub(super) struct Transmission {
    pub frame: Frame,
    pub done: oneshot::Sender<Result<()>>,
}

impl Registry {
    /// 替换已登记设备的连接，旧连接的排队写入随断开失败。
    pub(super) fn attach(
        &self,
        board: &str,
        id: [u8; 6],
        cancelled: CancellationToken,
    ) -> mpsc::Receiver<Transmission> {
        let (send, receiver) = mpsc::channel(WRITE_QUEUE_SIZE);
        let old = self
            .sessions
            .lock()
            .expect("设备会话注册表锁未中毒")
            .insert(
                board.to_owned(),
                Active {
                    id,
                    cancelled,
                    send,
                },
            );
        if let Some(old) = old {
            old.cancelled.cancel();
        }
        receiver
    }

    /// 只移除正在退出的连接，保留已接管的新连接。
    pub(super) fn detach(&self, board: &str, id: [u8; 6]) {
        let mut sessions = self.sessions.lock().expect("设备会话注册表锁未中毒");
        if sessions.get(board).is_some_and(|current| current.id == id) {
            sessions.remove(board);
        }
    }

    /// 为同一设备的命令及归属变更建立串行临界区。等待锁期间不持有同步映射锁。
    pub async fn operation(&self, board: &str) -> OwnedMutexGuard<()> {
        let operation = {
            let mut operations = self.operations.lock().expect("设备操作注册表锁未中毒");
            if operations.len() >= 8192 {
                operations.retain(|_, operation| operation.strong_count() > 0);
            }
            if let Some(existing) = operations.get(board).and_then(Weak::upgrade) {
                existing
            } else {
                let lock = Arc::new(tokio::sync::Mutex::new(()));
                operations.insert(board.to_owned(), Arc::downgrade(&lock));
                lock
            }
        };
        operation.lock_owned().await
    }

    /// 当前地址已有设备会话时允许发送，断线由实际写入再次判定。
    pub fn connected(&self, board: &str) -> bool {
        self.sessions
            .lock()
            .expect("设备会话注册表锁未中毒")
            .contains_key(board)
    }

    /// 提供重试扫描使用的当前设备快照，下发前仍须校验在线和订单归属。
    pub fn online_devices(&self) -> Vec<String> {
        self.sessions
            .lock()
            .expect("设备会话注册表锁未中毒")
            .keys()
            .cloned()
            .collect()
    }

    /// 有界入队并等待写入结果。超时的命令可能已触发执行，由上层安排补偿。
    pub async fn send(&self, board: &str, frame: Frame) -> Result<()> {
        let sender = self
            .sessions
            .lock()
            .expect("设备会话注册表锁未中毒")
            .get(board)
            .map(|session| session.send.clone())
            .context("设备当前不在线")?;
        let (done, result) = oneshot::channel();
        sender
            .try_send(Transmission { frame, done })
            .map_err(|_| anyhow::anyhow!("设备写队列不可用"))?;
        timeout(SEND_DEADLINE, result)
            .await
            .context("等待设备写入超时")?
            .context("设备会话已关闭")?
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn replacements_preserve_the_current_sender_and_bound_the_queue() {
        let registry = Registry::default();
        let ended = CancellationToken::new();
        let mut old = registry.attach("board", [1; 6], ended.clone());
        let mut current = registry.attach("board", [2; 6], CancellationToken::new());
        assert!(ended.is_cancelled());
        assert!(old.recv().await.is_none());
        registry.detach("board", [1; 6]);
        assert!(registry.connected("board"));
        let frame = Frame {
            command: 0xb9,
            session: [3; 6],
            data: vec![1],
        };
        let (sent, received) = tokio::join!(registry.send("board", frame.clone()), async {
            let transmission = current.recv().await.unwrap();
            transmission.done.send(Ok(())).unwrap();
            transmission.frame
        });
        assert!(sent.is_ok());
        assert_eq!(received, frame);
        let sender = registry
            .sessions
            .lock()
            .unwrap()
            .get("board")
            .unwrap()
            .send
            .clone();
        for _ in 0..WRITE_QUEUE_SIZE {
            let (done, _) = oneshot::channel();
            assert!(
                sender
                    .try_send(Transmission {
                        frame: frame.clone(),
                        done
                    })
                    .is_ok()
            );
        }
        assert!(registry.send("board", frame).await.is_err());
        registry.detach("board", [2; 6]);
        assert!(!registry.connected("board"));
    }
}

#[cfg(test)]
mod recovery_tests {
    use super::*;
    use crate::{commands::retry_stops, ops::Scanners};
    use backend_infra::mysql::{self, Isolation, PoolLimits};

    #[tokio::test]
    #[ignore = "需要隔离 Gateway MySQL"]
    async fn stale_start_recovers_with_original_stop_session() -> Result<()> {
        let db = mysql::connect(
            &std::env::var("TEST_MYSQL_URL")?,
            std::path::Path::new(&std::env::var("TEST_MYSQL_CA")?),
            PoolLimits {
                max_connections: 1,
                ..Default::default()
            },
            Isolation::ReadCommitted,
        )
        .await?;
        sqlx::query("CREATE TEMPORARY TABLE charge_command (command_id VARCHAR(36), device_id VARCHAR(32), port_no TINYINT UNSIGNED, port_id BIGINT UNSIGNED, order_no VARCHAR(16), stop_session_id VARCHAR(12), status VARCHAR(12), sent_at DATETIME(3), updated_at DATETIME(3), stop_sent_at DATETIME(3), error VARCHAR(255))").execute(&db).await?;
        sqlx::query("CREATE TEMPORARY TABLE device_port (id BIGINT UNSIGNED, device_id VARCHAR(32), port_no TINYINT UNSIGNED, current_order_id VARCHAR(16), status VARCHAR(12))").execute(&db).await?;
        for (port, status, age, owner) in [
            (1, "sent", 120, "orig"),
            (2, "sent", 0, "orig"),
            (3, "acked", 120, "orig"),
            (4, "sent", 120, "other"),
        ] {
            sqlx::query("INSERT INTO charge_command VALUES (?,'fixture',?,?,'orig','010203040506',?,UTC_TIMESTAMP(3) - INTERVAL ? SECOND,UTC_TIMESTAMP(3),NULL,NULL)")
                .bind(port.to_string()).bind(port).bind(port).bind(status).bind(age).execute(&db).await?;
            sqlx::query("INSERT INTO device_port VALUES (?,'fixture',?,?,'idle')")
                .bind(port)
                .bind(port)
                .bind(owner)
                .execute(&db)
                .await?;
        }
        let registry = Arc::new(Registry::default());
        let stop = CancellationToken::new();
        let mut receiver = registry.attach("fixture", [0; 6], stop.clone());
        let task = tokio::spawn(retry_stops(
            db.clone(),
            registry,
            Arc::new(Scanners::default()),
            stop.clone(),
        ));
        let transmission = timeout(Duration::from_secs(12), receiver.recv())
            .await?
            .context("缺少补偿停止")?;
        let frame = transmission.frame;
        stop.cancel();
        transmission.done.send(Ok(())).unwrap();
        task.await??;
        assert_eq!(
            frame,
            protocol_dc589::platform::stop_frame([1, 2, 3, 4, 5, 6], 1)?
        );
        let marked: Vec<String> = sqlx::query_scalar("SELECT command_id FROM charge_command WHERE status='stopping' AND stop_sent_at IS NOT NULL").fetch_all(&db).await?;
        assert_eq!(marked, ["1"]);
        Ok(())
    }
}

#[cfg(test)]
mod start_race;
