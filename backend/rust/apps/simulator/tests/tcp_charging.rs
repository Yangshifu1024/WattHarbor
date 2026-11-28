use std::{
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
    let _simulator = Simulator(
        Command::new(env!("CARGO_BIN_EXE_simulator"))
            .args([
                "--gateway",
                &listener.local_addr().unwrap().to_string(),
                "--scenario",
                "stop-on-command",
                "--control",
                "",
            ])
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .unwrap(),
    );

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
