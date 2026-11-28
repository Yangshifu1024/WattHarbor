use std::{
    path::Path,
    process::{Child, Command, Stdio},
    time::Duration,
};

use futures_util::{SinkExt, StreamExt};
use protocol_dc589::{Codec, Frame, decode, encode};
use serde_json::{Value, json};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::{TcpListener, TcpStream},
    time::timeout,
};
use tokio_util::codec::Framed;

/// 测试结束或断言失败时回收模拟器进程。
struct Simulator(Child);

impl Simulator {
    /// 启动使用测试 TCP 端口的设备，按需启用独立状态文件。
    fn start(listener: &TcpListener, state: Option<&Path>, power: u16) -> Self {
        Self::with_control(listener, state, power, "")
    }

    /// 启动指定环回控制地址的设备。
    fn with_control(
        listener: &TcpListener,
        state: Option<&Path>,
        power: u16,
        control: &str,
    ) -> Self {
        let mut cmd = Command::new(env!("CARGO_BIN_EXE_simulator"));
        cmd.args([
            "--gateway",
            &listener.local_addr().unwrap().to_string(),
            "--scenario",
            "stop-on-command",
            "--control",
            control,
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

/// 经实际 HTTP 控制接口递交一次模拟操作。
async fn event(control: &str, body: Value) -> (u16, Value) {
    timeout(Duration::from_secs(5), async {
        let mut socket = TcpStream::connect(control).await.unwrap();
        let body = body.to_string();
        socket.write_all(format!("POST /events HTTP/1.1\r\nHost: {control}\r\nConnection: close\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{body}", body.len()).as_bytes()).await.unwrap();
        let mut response = String::new();
        socket.read_to_string(&mut response).await.unwrap();
        let (head, body) = response.split_once("\r\n\r\n").unwrap();
        let status = head.split_ascii_whitespace().nth(1).unwrap().parse().unwrap();
        (status, serde_json::from_str(body).unwrap())
    }).await.unwrap()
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

#[tokio::test]
async fn fault_reports_replay_in_order_and_keep_port_power_consistent() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("simulator.json");
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let control = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let address = control.local_addr().unwrap().to_string();
    drop(control);
    let simulator = Simulator::with_control(&listener, Some(&path), 2500, &address);
    let start = wire("EE1BB70102030405060100123456789012340002020000000000000014");
    let mut stream = register(&listener).await;
    stream.send(start.clone()).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [0, 1]);
    assert_eq!(
        event(&address, json!({"type":"fault","port":1,"code":5}))
            .await
            .0,
        400
    );
    assert_eq!(
        event(&address, json!({"type":"temperature","temperature_c":206}))
            .await
            .0,
        400
    );
    assert_eq!(
        event(&address, json!({"type":"voltage","voltage_v":231}))
            .await
            .0,
        200
    );
    assert_eq!(
        event(&address, json!({"type":"temperature","temperature_c":80}))
            .await
            .0,
        200
    );
    let hot = wire("EE0DC0000000000000FFAA82E700FD");
    assert_eq!(receive(&mut stream, 0xc0).await, hot);
    assert_eq!(
        event(&address, json!({"type":"smoke","code":1})).await.0,
        200
    );
    assert_eq!(
        event(&address, json!({"type":"fault","port":1,"code":3}))
            .await
            .0,
        200
    );
    let output_fault = wire("EE0DC0000000000000010382E700AA");
    // 同一整机端口的烟感等待高温确认，1 号端口仍可独立发送。
    assert_eq!(receive(&mut stream, 0xc0).await, output_fault);
    let faulted = receive(&mut stream, 0xa4).await;
    assert_eq!(&faulted.data[17..26], &[2, 231, 0, 130, 2, 3, 0, 1, 1]);
    assert_eq!(&faulted.data[faulted.data.len() - 2..], &[0, 0]);
    drop(simulator);
    drop(stream);

    let _simulator = Simulator::with_control(&listener, Some(&path), 1500, &address);
    let mut stream = register(&listener).await;
    assert_eq!(receive(&mut stream, 0xc0).await, output_fault);
    assert_eq!(receive(&mut stream, 0xc0).await, hot);
    let mut rejected = wire("EE0AC100000000000000FF34");
    rejected.data[0] = 1;
    stream.send(rejected).await.unwrap();
    stream.send(start.clone()).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [1, 1]);
    let saved = || serde_json::from_slice::<Value>(&std::fs::read(&path).unwrap()).unwrap();
    assert_eq!(saved()["pending"].as_array().unwrap().len(), 3);
    let device_ack = wire("EE0AC100000000000000FF34");
    stream.send(device_ack.clone()).await.unwrap();
    assert_eq!(
        receive(&mut stream, 0xc0).await,
        wire("EE0DC0000000000000FFBB82E700EC")
    );
    stream.send(device_ack).await.unwrap();
    stream.send(wire("EE0AC10000000000000001CA")).await.unwrap();
    stream.send(start.clone()).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [1, 1]);
    assert_eq!(saved()["pending"], json!([]));

    assert_eq!(
        event(&address, json!({"type":"temperature","temperature_c":25}))
            .await
            .0,
        200
    );
    assert_eq!(
        event(&address, json!({"type":"smoke","code":0})).await.0,
        200
    );
    let (status, reply) = event(&address, json!({"type":"fault","port":1,"code":0})).await;
    assert_eq!(status, 200);
    assert_eq!(reply["state"]["ports"]["1"]["fault"], 0);
    assert_eq!(reply["state"]["smoke"], false);
    // A4 队列中可能还有操作之间发出的中间状态，只等待清除全部故障后的状态。
    timeout(Duration::from_secs(5), async {
        loop {
            let heartbeat = receive(&mut stream, 0xa4).await;
            if heartbeat.data[17] == 0 && heartbeat.data[22] == 1 {
                assert_eq!(
                    &heartbeat.data[heartbeat.data.len() - 2..],
                    &2500_u16.to_le_bytes()
                );
                break;
            }
        }
    })
    .await
    .unwrap();
    stream.send(start).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [0, 1]);

    assert_eq!(
        event(&address, json!({"type":"fault","port":1,"code":4}))
            .await
            .0,
        200
    );
    assert_eq!(&receive(&mut stream, 0xc0).await.data[..2], &[1, 4]);
    stream.send(wire("EE09B901020304050601B6")).await.unwrap();
    assert_eq!(receive(&mut stream, 0xba).await.data, [4, 1]);
    let end = receive(&mut stream, 0xbb).await;
    assert_eq!(end.data[40], 7);
}
