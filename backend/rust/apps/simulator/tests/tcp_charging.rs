use std::{
    path::Path,
    process::{Child, Command, Stdio},
    time::Duration,
};

use futures_util::{SinkExt, StreamExt};
use protocol_dc589::{Codec, Frame, decode, encode};
use tokio::{
    net::{TcpListener, TcpStream},
    time::timeout,
};
use tokio_util::codec::Framed;

/// 测试结束或断言失败时回收模拟器进程。
struct Simulator(Child);

impl Simulator {
    /// 启动使用测试 TCP 端口的设备，按需启用独立状态文件。
    fn start(listener: &TcpListener, state: Option<&Path>, power: u16) -> Self {
        let mut cmd = Command::new(env!("CARGO_BIN_EXE_simulator"));
        cmd.args([
            "--gateway",
            &listener.local_addr().unwrap().to_string(),
            "--scenario",
            "stop-on-command",
            "--control",
            "",
            "--power",
            &power.to_string(),
        ]);
        if let Some(state) = state {
            cmd.arg("--state-file").arg(state);
        }
        Self(
            cmd.stdout(Stdio::null())
                .stderr(Stdio::null())
                .spawn()
                .unwrap(),
        )
    }
}

impl Drop for Simulator {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

/// 解码从 Go 生成的测试帧，样本格式错误时退出测试。
fn wire(hex: &str) -> Frame {
    let raw: Vec<_> = (0..hex.len())
        .step_by(2)
        .map(|index| u8::from_str_radix(&hex[index..index + 2], 16).unwrap())
        .collect();
    decode(&raw).unwrap()
}

/// 等待一条指定指令，上限十秒。对途中收到的校时请求和心跳回送 Go 夹具。
async fn receive(stream: &mut Framed<TcpStream, Codec>, wanted: u8) -> Frame {
    timeout(Duration::from_secs(10), async {
        loop {
            let frame = stream.next().await.unwrap().unwrap();
            match frame.command {
                0xa8 => stream
                    .send(wire("EE0EA9000000000000261128213000A9"))
                    .await
                    .unwrap(),
                0xa4 => stream.send(wire("EE09A500000000000001AD")).await.unwrap(),
                _ => {}
            }
            if frame.command == wanted {
                return frame;
            }
        }
    })
    .await
    .unwrap()
}

/// 在本机临时监听地址上接受设备并回复 A1 与 A6，允许连接重置后的注册。
async fn register(listener: &TcpListener) -> Framed<TcpStream, Codec> {
    let (socket, _) = timeout(Duration::from_secs(10), listener.accept())
        .await
        .unwrap()
        .unwrap();
    let mut stream = Framed::new(socket, Codec);
    receive(&mut stream, 0xa0).await;
    stream
        .send(wire("EE0FA101020304050600261128213000A7"))
        .await
        .unwrap();
    stream
        .send(wire("EE0BA60102030405063C000197"))
        .await
        .unwrap();
    stream
}

#[tokio::test]
async fn stop_replays_identical_end_on_reconnect_until_acknowledged() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let _simulator = Simulator::start(&listener, None, 1500);

    let mut stream = register(&listener).await;
    let start = wire("EE1BB70102030405060100123456789012340002020000000000000014");
    let idle = receive(&mut stream, 0xa4).await;
    assert_eq!(&idle.data[22..], &[0, 0, 0]);
    stream.send(start.clone()).await.unwrap();
    assert_eq!(
        receive(&mut stream, 0xb8).await,
        wire("EE0AB80102030405060001B4")
    );
    let charging = receive(&mut stream, 0xa4).await;
    assert_eq!(&charging.data[22..26], &[1, 0, 1, 1]);
    assert_eq!(
        &charging.data[charging.data.len() - 2..],
        &1500_u16.to_le_bytes()
    );

    let mut retry = start.clone();
    retry.session = [6, 5, 4, 3, 2, 1];
    retry.data[11] = 9;
    stream.send(retry).await.unwrap();
    let reply = receive(&mut stream, 0xb8).await;
    assert_eq!(reply.session, [6, 5, 4, 3, 2, 1]);
    assert_eq!(reply.data, [0, 1]);

    let stop = wire("EE09B901020304050601B6");
    stream.send(stop.clone()).await.unwrap();
    assert_eq!(
        receive(&mut stream, 0xba).await,
        wire("EE0ABA0102030405061001A6")
    );
    let end = receive(&mut stream, 0xbb).await;
    assert_eq!(&end.data[2..10], &start.data[1..9]);
    assert_eq!(end.data[40], 7);
    assert!(end.data[22] <= 2, "重复 B7 改变了首次授权");
    stream.send(stop).await.unwrap();
    assert_eq!(receive(&mut stream, 0xba).await.data, [1, 1]);
    drop(stream);

    let mut stream = register(&listener).await;
    assert_eq!(
        encode(&receive(&mut stream, 0xbb).await).unwrap(),
        encode(&end).unwrap()
    );
    let mut new_order = start.clone();
    new_order.data[8] = 0x35;
    let mut wrong_ack = wire("EE0ABC0000000000000001B7");
    wrong_ack.data[1] = 2;
    stream.send(wrong_ack).await.unwrap();
    stream.send(new_order.clone()).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [2, 1]);

    stream.send(wire("EE0ABC0000000000000001B7")).await.unwrap();
    stream.send(start).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [2, 1]);
    stream.send(new_order).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [0, 1]);
}

#[tokio::test]
async fn process_restart_recovers_active_order_and_original_end_frame() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("simulator.json");
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let start = wire("EE1BB70102030405060100123456789012340002020000000000000014");

    let simulator = Simulator::start(&listener, Some(&path), 2500);
    let mut stream = register(&listener).await;
    stream.send(start.clone()).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [0, 1]);
    // 在 B8 后立即杀掉进程，依赖命令应答前的检查点恢复活动订单。
    drop(simulator);
    drop(stream);

    let simulator = Simulator::start(&listener, Some(&path), 1500);
    let mut stream = register(&listener).await;
    let charging = receive(&mut stream, 0xa4).await;
    assert_eq!(&charging.data[22..26], &[1, 0, 1, 1]);
    assert_eq!(
        &charging.data[charging.data.len() - 2..],
        &2500_u16.to_le_bytes()
    );
    stream.send(wire("EE09B901020304050601B6")).await.unwrap();
    assert_eq!(receive(&mut stream, 0xba).await.data, [0x10, 1]);
    let original = encode(&receive(&mut stream, 0xbb).await).unwrap();
    // BB 已发出但 BC 尚未到达，恢复必须重发完整的原始字节。
    drop(simulator);
    drop(stream);

    let _simulator = Simulator::start(&listener, Some(&path), 1500);
    let mut stream = register(&listener).await;
    assert_eq!(encode(&receive(&mut stream, 0xbb).await).unwrap(), original);
    stream.send(wire("EE0ABC0000000000000001B7")).await.unwrap();
    stream.send(start).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [2, 1]);
    let state: serde_json::Value = serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap();
    assert_eq!(state["pending"], serde_json::json!([]));
    assert_eq!(state["active"], serde_json::json!([]));
}

#[tokio::test]
async fn checkpoint_failure_exits_without_acknowledging_start() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("simulator.json");
    let backup = dir.path().join("before.json");
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let mut simulator = Simulator::start(&listener, Some(&path), 1500);
    let mut stream = register(&listener).await;
    receive(&mut stream, 0xa4).await;

    // 把目标替换成目录，使下一次文件原子替换失败。上一份检查点仍可读取。
    std::fs::rename(&path, &backup).unwrap();
    std::fs::create_dir(&path).unwrap();
    stream
        .send(wire(
            "EE1BB70102030405060100123456789012340002020000000000000014",
        ))
        .await
        .unwrap();
    timeout(Duration::from_secs(10), async {
        while let Some(Ok(frame)) = stream.next().await {
            assert_ne!(frame.command, 0xb8);
        }
    })
    .await
    .unwrap();
    assert!(!simulator.0.wait().unwrap().success());
    let state: serde_json::Value = serde_json::from_slice(&std::fs::read(backup).unwrap()).unwrap();
    assert_eq!(state["active"], serde_json::json!([]));
}
