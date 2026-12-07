use std::{
    path::Path,
    process::{Child, Command, Stdio},
    time::Duration,
};

use futures_util::{SinkExt, StreamExt};
use protocol_dc589::{Codec, CodecError, Frame, decode, encode};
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
        Self::with_scenario(listener, state, power, control, "stop-on-command", &[])
    }

    /// 启动指定场景的模拟器，可覆盖测试计时。
    fn with_scenario(
        listener: &TcpListener,
        state: Option<&Path>,
        power: u16,
        control: &str,
        scenario: &str,
        extra: &[&str],
    ) -> Self {
        let mut cmd = Command::new(env!("CARGO_BIN_EXE_simulator"));
        cmd.args([
            "--gateway",
            &listener.local_addr().unwrap().to_string(),
            "--scenario",
            scenario,
            "--control",
            control,
            "--power",
            &power.to_string(),
        ]);
        cmd.args(extra);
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
    receive_until(stream, |command| command == wanted).await
}

/// 读到调用方关注的首条报文，上限十秒。
async fn receive_until(
    stream: &mut Framed<TcpStream, Codec>,
    wanted: impl Fn(u8) -> bool,
) -> Frame {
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
            if wanted(frame.command) {
                return frame;
            }
        }
    })
    .await
    .unwrap()
}

/// 为模拟器控制接口选取独立的环回地址。
fn control_address() -> String {
    std::net::TcpListener::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .to_string()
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
async fn fault_scenario_saves_the_end_report_before_sending() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("simulator.json");
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let _simulator = Simulator::with_scenario(
        &listener,
        Some(&path),
        1500,
        "",
        "fault",
        &["--fault-after-seconds", "1"],
    );
    let mut stream = register(&listener).await;
    stream
        .send(wire(
            "EE1BB70102030405060100123456789012340002020000000000000014",
        ))
        .await
        .unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [0, 1]);
    let fault = receive(&mut stream, 0xc0).await;
    assert_eq!(fault.data, [1, 0x35, 75, 220, 0]);
    let end = receive(&mut stream, 0xbb).await;
    assert_eq!(end.data[40], 3);
    let saved: Value = serde_json::from_slice(&std::fs::read(path).unwrap()).unwrap();
    assert_eq!(saved["active"], json!([]));
    let queued = saved["pending"].as_array().unwrap();
    assert!(queued.contains(&json!(encode(&fault).unwrap())));
    assert!(queued.contains(&json!(encode(&end).unwrap())));
}

#[tokio::test]
async fn silent_scenario_sends_initial_time_request_then_holds_the_connection() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = control_address();
    let _simulator = Simulator::with_scenario(&listener, None, 1500, &address, "silent", &[]);
    let mut stream = register(&listener).await;
    receive(&mut stream, 0xa8).await;
    let (_, snapshot) = event(&address, json!({"type":"state"})).await;
    assert_eq!(snapshot["state"]["online"], true);
    assert_eq!(event(&address, json!({"type":"request-time"})).await.0, 400);
    assert!(
        timeout(Duration::from_millis(350), stream.next())
            .await
            .is_err()
    );
}

#[tokio::test]
async fn reconnect_keeps_the_order_and_reboot_ends_it() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = control_address();
    let _simulator = Simulator::with_scenario(
        &listener,
        None,
        1500,
        &address,
        "reconnect",
        &["--reconnect-after-seconds", "2"],
    );
    let mut stream = register(&listener).await;
    receive(&mut stream, 0xa8).await;
    assert_eq!(event(&address, json!({"type":"request-time"})).await.0, 200);
    receive(&mut stream, 0xa8).await;
    stream
        .send(wire(
            "EE1BB70102030405060100123456789012340002020000000000000014",
        ))
        .await
        .unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [0, 1]);
    timeout(Duration::from_secs(4), async {
        while stream.next().await.is_some() {}
    })
    .await
    .unwrap();

    let mut stream = register(&listener).await;
    let active = receive(&mut stream, 0xa4).await;
    assert_eq!(active.data[22], 1);
    // 本地断线保留充电，A2 复位结束充电。
    assert_eq!(event(&address, json!({"type":"disconnect"})).await.0, 200);
    let mut stream = register(&listener).await;
    let mut data = vec![0; 10];
    data[0] = 1;
    stream
        .send(Frame {
            command: 0xa2,
            session: [1, 2, 3, 4, 5, 6],
            data,
        })
        .await
        .unwrap();
    // 复位时 TCP 可能在 BB 到达之前断开。下一次注册必须重发原报告。
    let reply = timeout(Duration::from_secs(3), async {
        let mut end = None;
        while let Some(frame) = stream.next().await {
            match frame {
                Ok(frame) => {
                    assert_ne!(frame.command, 0xa3);
                    if frame.command == 0xbb {
                        end = Some(frame);
                    }
                }
                Err(CodecError::Io(_)) => break,
                Err(error) => panic!("复位前收到非法报文：{error}"),
            }
        }
        end
    })
    .await
    .unwrap();
    let mut stream = register(&listener).await;
    let end = receive(&mut stream, 0xbb).await;
    assert_eq!(end.data[40], 3);
    if let Some(reply) = reply {
        assert_eq!(end, reply);
    }
    assert_eq!(event(&address, json!({"type":"restart"})).await.0, 200);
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
    let address = control_address();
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
    // 温度达到默认阈值且烟感置位时，整机状态同时带高温位和烟感位，值为 3。
    assert_eq!(&faulted.data[17..26], &[3, 231, 0, 130, 2, 3, 0, 1, 1]);
    assert_eq!(&faulted.data[faulted.data.len() - 2..], &[0, 0]);
    drop(simulator);
    drop(stream);

    let address = control_address();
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

#[tokio::test]
async fn online_card_is_sent_once_per_placement_and_status_survives_restart() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("simulator.json");
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = control_address();
    let simulator = Simulator::with_control(&listener, Some(&path), 2500, &address);
    let mut stream = register(&listener).await;
    let card = 17564161_u32;
    let placement = json!({"type":"card","port":2,"card":card});
    let balance = json!({"type":"balance","card":card});
    let is_card_request = |command| matches!(command, 0xb6 | 0xd0);
    let swipe = wire("EE12B60000000000000201020C010A00000000A2");
    let query = wire("EE0DD00000000000000001020C01D3");
    let balance_reply = wire("EE0FD10000000000000001020C016400B4");
    let denied = wire("EE11BD0000000000000001020C0158000000FA");
    let mut heartbeat_setting = wire("EE0BA60102030405063C000197");
    heartbeat_setting.session = [6, 5, 4, 3, 2, 1];

    assert_eq!(
        event(&address, json!({"type":"card","port":2,"card":0}))
            .await
            .0,
        400
    );
    let (code, snapshot) = event(&address, placement.clone()).await;
    assert_eq!(code, 200);
    assert_eq!(snapshot["state"]["ports"]["2"]["present_card"], card);
    assert_eq!(receive_until(&mut stream, is_card_request).await, swipe);
    assert_eq!(event(&address, placement.clone()).await.0, 200);
    assert_eq!(
        event(&address, json!({"type":"card","port":2,"card":27}))
            .await
            .0,
        400
    );
    assert_eq!(event(&address, balance.clone()).await.0, 200);
    // 余额查询作为屏障。如果重复贴卡产生 B6，它会出现在 D0 之前。
    assert_eq!(receive_until(&mut stream, is_card_request).await, query);
    stream.send(denied).await.unwrap();
    stream.send(heartbeat_setting.clone()).await.unwrap();
    timeout(Duration::from_secs(5), async {
        while receive(&mut stream, 0xa7).await.session != heartbeat_setting.session {}
    })
    .await
    .unwrap();
    let (_, snapshot) = event(&address, json!({"type":"state"})).await;
    assert_eq!(
        snapshot["state"]["cards"][card.to_string()],
        json!({"valid":true,"balance_tenths":88,"denied":true})
    );
    drop(simulator);
    drop(stream);

    let address = control_address();
    let _simulator = Simulator::with_control(&listener, Some(&path), 1500, &address);
    let mut stream = register(&listener).await;
    let (code, snapshot) = event(&address, placement.clone()).await;
    assert_eq!(code, 200);
    assert_eq!(snapshot["state"]["ports"]["2"]["present_card"], card);
    assert_eq!(snapshot["state"]["cards"][card.to_string()]["denied"], true);
    assert_eq!(event(&address, balance).await.0, 200);
    assert_eq!(receive_until(&mut stream, is_card_request).await, query);
    stream.send(balance_reply).await.unwrap();

    let (code, snapshot) = event(&address, json!({"type":"remove-card","port":2})).await;
    assert_eq!(code, 200);
    assert_eq!(snapshot["state"]["ports"]["2"]["present_card"], 0);
    assert_eq!(event(&address, placement).await.0, 200);
    assert_eq!(receive_until(&mut stream, is_card_request).await, swipe);
    let start = wire("EE1BB70102030405060200000000000000020403580201020C015800A0");
    stream.send(start).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [0, 2]);
    let (_, snapshot) = event(&address, json!({"type":"state"})).await;
    assert_eq!(
        snapshot["state"]["cards"][card.to_string()],
        json!({"valid":true,"balance_tenths":100,"denied":false})
    );
    let stop = Frame {
        command: 0xb9,
        session: [1, 2, 3, 4, 5, 6],
        data: vec![2],
    };
    stream.send(stop).await.unwrap();
    assert_eq!(receive(&mut stream, 0xba).await.data, [0x10, 2]);
    let end = receive(&mut stream, 0xbb).await;
    assert_eq!(end.data[29], 3);
    assert_eq!(&end.data[36..40], &card.to_le_bytes());
}

#[tokio::test]
async fn board_config_and_removal_power_survive_restart() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("simulator.json");
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = control_address();
    let simulator = Simulator::with_control(&listener, Some(&path), 1500, &address);
    let mut stream = register(&listener).await;
    let read = wire("EE09C501020304050600CB");
    let factory = wire(
        "EE29C601020304050600043C003C000A00E803D007B80BA00F8813646464646400320008072C01B82250E3",
    );
    let set = wire(
        "EE29C301020304050600023C003C000F00E903D007B80BA00F8813646464646400320008079001D2045F1B",
    );
    let expected_config = wire(
        "EE29C601020304050600023C003C000F00E903D007B80BA00F8813646464646400320008079001D2045F1E",
    );
    let query_power = wire("EE0EE0010203040506000000000000E9");
    let expected_power = wire("EE0EE101020304050600007D00000095");

    stream.send(read.clone()).await.unwrap();
    assert_eq!(receive(&mut stream, 0xc6).await, factory);
    stream.send(set.clone()).await.unwrap();
    assert_eq!(
        receive(&mut stream, 0xc4).await,
        wire("EE09C401020304050600CA")
    );
    let mut invalid = set;
    invalid.data[32] = 49;
    stream.send(invalid).await.unwrap();
    assert_eq!(
        receive(&mut stream, 0xc4).await,
        wire("EE09C40102030405060DC7")
    );
    stream.send(read.clone()).await.unwrap();
    assert_eq!(receive(&mut stream, 0xc6).await, expected_config);
    stream
        .send(wire("EE0EE001020304050601007D00000095"))
        .await
        .unwrap();
    assert_eq!(
        receive(&mut stream, 0xe1).await,
        wire("EE0EE101020304050601007D00000094")
    );
    drop(simulator);
    drop(stream);

    let _simulator = Simulator::with_control(&listener, Some(&path), 1500, &address);
    let mut stream = register(&listener).await;
    let mut read_old_firmware = read.clone();
    read_old_firmware.data.clear();
    stream.send(read_old_firmware).await.unwrap();
    assert_eq!(receive(&mut stream, 0xc6).await, expected_config);
    stream.send(query_power.clone()).await.unwrap();
    assert_eq!(receive(&mut stream, 0xe1).await, expected_power);
    let mut invalid_power = query_power.clone();
    invalid_power.data[1] = 1;
    stream.send(invalid_power).await.unwrap();
    assert_eq!(
        receive(&mut stream, 0xe1).await.data,
        [2, 1, 0xf1, 0xff, 0, 0]
    );
    stream.send(query_power).await.unwrap();
    assert_eq!(receive(&mut stream, 0xe1).await, expected_power);

    let (_, snapshot) = event(&address, json!({"type":"state"})).await;
    assert_eq!(snapshot["state"]["temperature_guard"], 95);
    assert_eq!(snapshot["state"]["remove_power_deciwatts"], 125);
    assert_eq!(snapshot["state"]["config"]["CardAmountCents"], 150);
    assert_eq!(
        event(&address, json!({"type":"card","port":1,"card":17564161}))
            .await
            .0,
        200
    );
    assert_eq!(receive(&mut stream, 0xb6).await.data[5], 15);
    let mut local = snapshot["state"]["config"].clone();
    local["FloatDeciWatts"] = 0.into();
    assert_eq!(
        event(&address, json!({"type":"config","config":local}))
            .await
            .0,
        400
    );
    local["FloatDeciWatts"] = 60.into();
    local["TemperatureGuard"] = 85.into();
    let (status, snapshot) = event(&address, json!({"type":"config","config":local})).await;
    assert_eq!(status, 200);
    assert_eq!(snapshot["state"]["temperature_guard"], 85);
    assert_eq!(
        event(&address, json!({"type":"request-config"})).await.0,
        200
    );
    assert_eq!(
        receive(&mut stream, 0xc7).await,
        wire("EE09C700000000000000CE")
    );
    stream.send(read).await.unwrap();
    let report = receive(&mut stream, 0xc6).await;
    assert_eq!(report.data[24..26], [60, 0]);
    assert_eq!(report.data[32], 85);
}

#[tokio::test]
async fn configured_band_and_removal_take_effect_on_active_order() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("simulator.json");
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = control_address();
    let _simulator = Simulator::with_control(&listener, Some(&path), 1500, &address);
    let mut stream = register(&listener).await;

    let mut config = wire(
        "EE29C301020304050600023C003C000F00E903D007B80BA00F8813646464646400320008079001D2045F1B",
    );
    config.data[19] = 80;
    config.data[28..30].copy_from_slice(&5_u16.to_le_bytes());
    stream.send(config).await.unwrap();
    assert_eq!(receive(&mut stream, 0xc4).await.data, [0]);
    let mut power = wire("EE0EE001020304050601007D00000095");
    power.data[2..4].copy_from_slice(&100_u16.to_le_bytes());
    stream.send(power).await.unwrap();
    assert_eq!(receive(&mut stream, 0xe1).await.data, [1, 0, 100, 0, 0, 0]);

    let mut start = wire("EE1BB70102030405060100123456789012340002020000000000000014");
    start.data[11] = 5;
    stream.send(start).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb8).await.data, [0, 1]);
    let band = receive(&mut stream, 0xc2).await;
    assert_eq!(band.data, [1, 1, 4, 0, 3, 0, 2, 0xdc, 5]);
    assert_eq!(
        event(
            &address,
            json!({"type":"power","port":1,"power_deciwatts":100})
        )
        .await
        .0,
        200
    );
    let end = receive(&mut stream, 0xbb).await;
    assert_eq!(&end.data[40..44], &[1, 2, 100, 0]);
}

#[tokio::test]
async fn all_port_and_single_port_queries_report_the_current_order() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let _simulator = Simulator::start(&listener, None, 1500);
    let mut stream = register(&listener).await;
    receive(&mut stream, 0xa8).await;
    let start = wire("EE1BB70102030405060100123456789012340002020000000000000014");
    stream.send(start.clone()).await.unwrap();
    receive(&mut stream, 0xb8).await;

    let session = [6, 5, 4, 3, 2, 1];
    for request in [0xfe, 0] {
        stream
            .send(Frame {
                command: 0xb0,
                session,
                data: vec![request],
            })
            .await
            .unwrap();
        let report = receive(&mut stream, 0xb1).await;
        assert_eq!(report.session, session);
        assert_eq!(&report.data[..7], &[0, 220, 0, 75, 2, 1, 0]);
        if request == 0xfe {
            assert_eq!(report.data.len(), 7);
        } else {
            assert_eq!(&report.data[7..9], &[1, 1]);
            assert_eq!(&report.data[19..21], &1500_u16.to_le_bytes());
        }
    }
    for (port, status) in [(1, 1), (2, 0), (3, 0xff)] {
        stream
            .send(Frame {
                command: 0xb2,
                session,
                data: vec![port],
            })
            .await
            .unwrap();
        let report = receive(&mut stream, 0xb3).await;
        assert_eq!(report.session, session);
        assert_eq!(&report.data[..2], &[port, status]);
        assert_eq!(report.data.len(), 36);
        if port == 1 {
            assert_eq!(&report.data[2..10], &start.data[1..9]);
            assert_eq!(report.data[23], 2);
            assert_eq!(&report.data[28..30], &1500_u16.to_le_bytes());
        } else {
            assert!(report.data[2..].iter().all(|&byte| byte == 0));
        }
    }
}

#[tokio::test]
async fn local_start_replays_original_report_until_valid_ack() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("simulator.json");
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let address = control_address();
    let simulator = Simulator::with_control(&listener, Some(&path), 1500, &address);
    let mut stream = register(&listener).await;
    receive(&mut stream, 0xa8).await;
    let input = json!({"type":"local-start","port":1,"consumer":1,"card":16909060});
    assert_eq!(event(&address, input.clone()).await.0, 200);
    let original = receive(&mut stream, 0xb4).await;
    assert_eq!(original.session, [0; 6]);
    assert_eq!(&original.data[..10], &[1, 1, 0, 0, 0, 0, 0, 0, 0, 0]);
    assert_eq!(&original.data[16..20], &[60, 0, 0, 0]);
    assert_eq!(original.data[23], 1);
    assert_eq!(&original.data[31..], &[10, 4, 3, 2, 1]);
    assert_eq!(event(&address, input.clone()).await.0, 400);
    drop(simulator);
    drop(stream);

    let address = control_address();
    let _simulator = Simulator::with_control(&listener, Some(&path), 0x05dc, &address);
    let mut stream = register(&listener).await;
    assert_eq!(receive(&mut stream, 0xb4).await, original);
    let mut wrong = wire("EE0AB50000000000000001BE");
    wrong.data[1] = 2;
    stream.send(wrong).await.unwrap();
    stream.send(wire("EE09B901020304050601B6")).await.unwrap();
    assert_eq!(receive(&mut stream, 0xba).await.data, [0x10, 1]);
    let end = receive(&mut stream, 0xbb).await;
    assert_eq!(end.data[29], 1);
    assert_eq!(&end.data[34..40], &[100, 0, 4, 3, 2, 1]);
    let state: Value = serde_json::from_slice(&std::fs::read(&path).unwrap()).unwrap();
    assert_eq!(state["pending"].as_array().unwrap().len(), 2);
    stream.send(wire("EE0AB50000000000000001BE")).await.unwrap();
    stream.send(wire("EE0ABC0000000000000001B7")).await.unwrap();
    stream.send(wire("EE09B201020304050601BD")).await.unwrap();
    assert_eq!(receive(&mut stream, 0xb3).await.data[1], 0);
    assert_eq!(event(&address, input).await.0, 200);
    assert_eq!(receive(&mut stream, 0xb4).await.data[23], 1);
}
