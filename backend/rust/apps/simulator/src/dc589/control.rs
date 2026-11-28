use std::{collections::BTreeMap, net::SocketAddr, time::Duration};

use anyhow::{Context, Result, ensure};
use axum::{
    Json, Router,
    body::Bytes,
    extract::{DefaultBodyLimit, State, rejection::BytesRejection},
    http::StatusCode,
    routing::{get, post},
};
use protocol_dc589::ConfigTable;
use serde::{Deserialize, Serialize};
use tokio::{
    net::TcpListener,
    sync::{mpsc, oneshot},
    time::timeout,
};

use super::{cards::CardStatus, health::Sensors};

/// 从进入设备队列到收到处理结果的总超时。
const REQUEST_TIMEOUT: Duration = Duration::from_secs(5);

/// 设备循环串行处理的本地控制指令，JSON 与现有 Go 接口使用相同的字段名。
#[derive(Deserialize)]
#[serde(tag = "type", rename_all = "kebab-case", deny_unknown_fields)]
pub(super) enum Event {
    /// 读取当前模拟板状态。
    State,
    /// 请求立即上报带端口状态的心跳。
    Heartbeat,
    /// 调整单个端口的接通功率。
    Power {
        /// 从 1 开始的端口号。
        port: u8,
        /// 接通且充电时的输出功率，0 至 65535，单位 0.1 W。
        #[serde(default)]
        power_deciwatts: u16,
    },
    /// 接通指定端口并恢复该端口配置的功率。
    Plug {
        /// 从 1 开始的端口号。
        port: u8,
    },
    /// 拔出指定端口，将有效充电功率置为零。
    Unplug {
        /// 从 1 开始的端口号。
        port: u8,
    },
    /// 调整整机当前温度，达到保护阈值时上报高温故障。
    Temperature {
        /// 当前温度，单位 °C。
        #[serde(default)]
        temperature_c: i16,
    },
    /// 调整整机电压，下次 A4 和 C0 携带新读数。
    Voltage {
        /// 输入电压，单位 V。
        #[serde(default)]
        voltage_v: u16,
    },
    /// 设置或清除烟感报警。
    Smoke {
        /// 零表示清除，非零表示报警。
        #[serde(default)]
        code: u8,
    },
    /// 设置或清除指定端口故障。
    Fault {
        /// 从 1 开始的端口号。
        port: u8,
        /// 0 为清除，3 为输出故障，4 为继电器粘连。
        #[serde(default)]
        code: u8,
    },
    /// 模拟在线卡贴到指定端口。
    Card {
        /// 从 1 开始的端口号。
        port: u8,
        /// 非零卡号。
        card: u32,
    },
    /// 从指定端口移走卡片。
    RemoveCard {
        /// 从 1 开始的端口号。
        port: u8,
    },
    /// 按非零卡号异步向平台查询状态和余额。
    Balance {
        /// 在线卡编号。
        card: u32,
    },
    /// 更新模拟板的本地五档参数。
    Config {
        /// 与 Go 模拟器一致的完整配置表。
        config: ConfigTable,
    },
    /// 手动执行旧固件的 C7 参数同步请求。
    RequestConfig,
    /// 向在线网关发送 A8 校时。
    RequestTime,
    /// 关闭当前连接，保留订单并自动重新注册。
    Disconnect,
    /// 模拟主板复位，结束活动充电后重新接入。
    Restart,
    /// 模拟投币、离线卡或按键启动。
    LocalStart {
        /// 从 1 开始的端口号。
        port: u8,
        /// 0 为投币，1 为离线卡，4 为免费按键。
        #[serde(default)]
        consumer: u8,
        /// 离线卡号，其余场景可填零。
        #[serde(default)]
        card: u32,
        /// 本地额度，零时采用配置的默认值。时间模式为分钟，电量为 0.01 kWh。
        #[serde(default)]
        quantity: u16,
    },
}

/// 排入设备循环的一次操作和对应的一次性回复。
pub(super) struct Request {
    /// 本次操作。
    pub(super) event: Event,
    /// 设备处理后的状态或用户输入错误。
    pub(super) reply: oneshot::Sender<Result<Snapshot, String>>,
}

/// 模拟器控制端当前公开的板、端口和活动充电视图。
#[derive(Serialize)]
pub(super) struct Snapshot {
    /// 当前 TCP 会话是否已注册。
    pub(super) online: bool,
    /// 模拟板的当前整机传感器读数和保护阈值。
    #[serde(flatten)]
    pub(super) sensors: Sensors,
    /// 按卡号索引的最新平台应答。
    pub(super) cards: BTreeMap<u32, CardStatus>,
    /// 当前参数表的 Go 兼容视图。
    pub(super) config: ConfigTable,
    /// E0 移除检测阈值，单位 0.1 W。
    pub(super) remove_power_deciwatts: u16,
    /// 以端口号为键的插接与配置功率。
    pub(super) ports: BTreeMap<u8, PortView>,
    /// 当前活动充电，依端口排列。
    pub(super) charging: Vec<ChargeView>,
    /// 当前空闲/充电心跳间隔，单位秒。
    pub(super) heartbeat_seconds: u16,
    /// 终端专用信息，HTTP 响应继续沿用现有 JSON。
    #[serde(skip)]
    pub(super) terminal: TerminalStatus,
}

/// 终端显示的板号、待确认报告和最近会话事件。
#[derive(Default)]
pub(super) struct TerminalStatus {
    /// 当前模拟板号。
    pub(super) board_id: String,
    /// 待确认 B4 数量。
    pub(super) starts: usize,
    /// 待确认 BB 数量。
    pub(super) ends: usize,
    /// 待确认 C0 数量。
    pub(super) faults: usize,
    /// 最新的会话日志，不含报文字节和卡号。
    pub(super) log: Vec<String>,
}

/// 本地控制的端口状态，保留 Go 的功率字段语义。
#[derive(Clone, Copy, Deserialize, Serialize)]
pub(super) struct PortView {
    /// 插头当前是否接通。
    pub(super) connected: bool,
    /// 端口配置功率，单位 0.1 W。拔出后保留配置，实际上报功率为零。
    pub(super) power_deciwatts: u16,
    /// 当前端口故障，0 表示正常，3 为输出故障，4 为继电器粘连。
    #[serde(default)]
    pub(super) fault: u8,
    /// 在端口旁的卡号，零表示无卡。
    #[serde(default)]
    pub(super) present_card: u32,
}

impl PortView {
    /// 返回有效输出，拔出或故障时为零，单位 0.1 W。
    pub(super) fn effective_power(self) -> u16 {
        if self.connected && self.fault == 0 {
            self.power_deciwatts
        } else {
            0
        }
    }
}

/// 控制端返回的活动充电标识与已累计电量。
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct ChargeView {
    /// 从 1 开始的充电端口号。
    pub(super) port: u8,
    /// 原始八字节设备订单号。
    pub(super) order: [u8; 8],
    /// B7 线缆模式原码。
    pub(super) mode: u8,
    /// 累计能量，单位 0.1 W·s，与 Go 状态中的 Energy 字段一致。
    pub(super) energy: u64,
}

/// API 成功返回 `state`，出错时返回 `error`。
#[derive(Serialize)]
struct Envelope {
    /// 操作成功后的最新状态。
    #[serde(skip_serializing_if = "Option::is_none")]
    state: Option<Snapshot>,
    /// 操作失败或输入无效时的提示。
    #[serde(skip_serializing_if = "Option::is_none")]
    error: Option<String>,
}

/// 打开本地控制端口。只接受数字形式的 IPv4 或 IPv6 环回地址。
pub(super) async fn bind(address: &str) -> Result<TcpListener> {
    let address: SocketAddr = address.parse().context("无效的控制地址，格式为 IP:端口")?;
    ensure!(address.ip().is_loopback(), "控制接口只能监听环回地址");
    TcpListener::bind(address).await.context("绑定控制接口失败")
}

/// 启动控制接口，事件和状态请求均由同一设备队列处理。
pub(super) async fn serve(listener: TcpListener, input: mpsc::Sender<Request>) -> Result<()> {
    axum::serve(listener, router(input))
        .await
        .context("运行控制接口失败")
}

/// 注册控制路由并将请求体限制在 4096 字节。
fn router(input: mpsc::Sender<Request>) -> Router {
    Router::new()
        .route("/state", get(state))
        .route("/events", post(event))
        .layer(DefaultBodyLimit::max(4096))
        .with_state(input)
}

/// 读取当前设备视图。
async fn state(State(input): State<mpsc::Sender<Request>>) -> (StatusCode, Json<Envelope>) {
    dispatch(&input, Event::State).await
}

/// 解析单个控制事件。JSON、未知字段和超出上限的请求体均返回 400。
async fn event(
    State(input): State<mpsc::Sender<Request>>,
    body: Result<Bytes, BytesRejection>,
) -> (StatusCode, Json<Envelope>) {
    let body = match body {
        Ok(body) => body,
        Err(err) => return failure(StatusCode::BAD_REQUEST, err.to_string()),
    };
    match serde_json::from_slice(&body) {
        Ok(event) => dispatch(&input, event).await,
        Err(err) => failure(StatusCode::BAD_REQUEST, err.to_string()),
    }
}

/// 将操作交给设备循环，并按 Go 接口返回输入错误或设备不可用。
async fn dispatch(input: &mpsc::Sender<Request>, event: Event) -> (StatusCode, Json<Envelope>) {
    match execute(input, event).await {
        Some(Ok(state)) => (
            StatusCode::OK,
            Json(Envelope {
                state: Some(state),
                error: None,
            }),
        ),
        Some(Err(err)) => failure(StatusCode::BAD_REQUEST, err),
        None => failure(StatusCode::SERVICE_UNAVAILABLE, "设备暂不可用".to_owned()),
    }
}

/// 将本地操作排入统一队列。设备结束或超时返回 None。
pub(super) async fn execute(
    input: &mpsc::Sender<Request>,
    event: Event,
) -> Option<Result<Snapshot, String>> {
    let exchange = async {
        let (reply, rx) = oneshot::channel();
        input.send(Request { event, reply }).await.ok()?;
        rx.await.ok()
    };
    timeout(REQUEST_TIMEOUT, exchange).await.ok().flatten()
}

/// 生成统一的本地控制错误回复。
fn failure(status: StatusCode, error: String) -> (StatusCode, Json<Envelope>) {
    (
        status,
        Json(Envelope {
            state: None,
            error: Some(error),
        }),
    )
}

#[cfg(test)]
mod tests {
    use axum::{
        body::{Body, to_bytes},
        http,
    };
    use serde_json::{Value, json};
    use tower::ServiceExt;

    use super::*;

    #[tokio::test]
    async fn accepts_power_and_returns_device_state() {
        let (tx, mut rx) = mpsc::channel(1);
        let request = http::Request::post("/events")
            .header("content-type", "application/json")
            .body(Body::from(
                r#"{"type":"power","port":1,"power_deciwatts":2500}"#,
            ))
            .unwrap();
        let device = async {
            let request: Request = rx.recv().await.unwrap();
            assert!(matches!(
                request.event,
                Event::Power {
                    port: 1,
                    power_deciwatts: 2500
                }
            ));
            assert!(
                request
                    .reply
                    .send(Ok(Snapshot {
                        online: true,
                        sensors: Sensors::default(),
                        cards: BTreeMap::new(),
                        config: ConfigTable::default(),
                        remove_power_deciwatts: 0,
                        ports: BTreeMap::from([(
                            1,
                            PortView {
                                connected: true,
                                power_deciwatts: 2500,
                                fault: 0,
                                present_card: 0,
                            }
                        )]),
                        charging: Vec::new(),
                        heartbeat_seconds: 60,
                        terminal: TerminalStatus::default(),
                    }))
                    .is_ok()
            );
        };
        let (response, ()) = tokio::join!(router(tx).oneshot(request), device);
        let response = response.unwrap();
        assert_eq!(response.status(), StatusCode::OK);
        let json: Value =
            serde_json::from_slice(&to_bytes(response.into_body(), 4096).await.unwrap()).unwrap();
        assert_eq!(json["state"]["online"], true);
        assert_eq!(
            json["state"]["ports"]["1"],
            json!({"connected":true,"power_deciwatts":2500,"fault":0,"present_card":0})
        );
    }

    #[tokio::test]
    async fn rejects_invalid_controls_before_enqueuing_an_event() {
        let (tx, mut rx) = mpsc::channel(1);
        assert!(bind("0.0.0.0:0").await.is_err());
        for body in [
            r#"{"type":"unplug","port":1,"extra":4}"#.to_owned(),
            r#"{"type":"power","port":1,"power_deciwatts":65536}"#.to_owned(),
            " ".repeat(4097),
        ] {
            let request = http::Request::post("/events")
                .body(Body::from(body))
                .unwrap();
            assert_eq!(
                router(tx.clone()).oneshot(request).await.unwrap().status(),
                StatusCode::BAD_REQUEST
            );
        }
        assert!(matches!(
            rx.try_recv(),
            Err(mpsc::error::TryRecvError::Empty)
        ));
    }
}
