//! 对照 DC589 规范的解析向量：整机状态销警、八档结束帧、A7 畸形回执、C6 长度、音量上限和离线 A1。

use protocol_dc589::platform;
use protocol_dc589::{
    ChargeEndReport, DeviceTelemetry, Frame, FrameError, Parameters, PortMeter, alert_recovered,
    charge_end, register_reply,
};
use time::{Date, Duration, Month};

fn frame(command: u8, data: Vec<u8>) -> Frame {
    Frame {
        command,
        session: [1, 2, 3, 4, 5, 6],
        data,
    }
}

#[test]
fn device_alert_recovers_by_status_bit() {
    let hot = DeviceTelemetry::HIGH_TEMPERATURE;
    let smoke = DeviceTelemetry::SMOKE;
    let voltage = DeviceTelemetry::INPUT_VOLTAGE;
    let reserved = 0b1111_1000;

    assert!(alert_recovered("high_temperature", Some(0), &[]));
    assert!(!alert_recovered("high_temperature", Some(hot), &[]));
    // 烟雾和预留位仍为 1 时，已恢复的高温位可以销警。
    assert!(alert_recovered(
        "high_temperature",
        Some(smoke | voltage | reserved),
        &[]
    ));
    assert!(!alert_recovered("smoke", Some(smoke | reserved), &[]));
    assert!(alert_recovered("smoke", Some(hot | reserved), &[]));
    assert!(!alert_recovered("device_fault", Some(voltage), &[]));
    assert!(alert_recovered(
        "device_fault",
        Some(hot | smoke | reserved),
        &[]
    ));
    assert!(!alert_recovered("smoke", None, &[0]));
    assert!(!alert_recovered("high_temperature", None, &[0]));
    assert!(!alert_recovered("device_fault", None, &[0]));

    // 端口故障不看整机状态。状态小于等于 2 为已恢复，3 和 4 仍是故障。
    assert!(alert_recovered("port_fault_1", Some(0xff), &[2]));
    assert!(!alert_recovered("port_fault_1", Some(0), &[3]));
    assert!(alert_recovered("port_fault_2", None, &[4, 1]));
    assert!(!alert_recovered("port_fault_2", Some(0), &[0]));
    assert!(!alert_recovered("port_fault_3", Some(0), &[0, 0]));
}

#[test]
fn end_report_accepts_bands_six_through_eight() {
    for band in 1..=8 {
        let report = end_frame(band).unwrap();
        assert_eq!(report.data[41], band);
        let parsed = platform::parse_end_report(&report).unwrap();
        assert_eq!(parsed.port, 1);
        assert_eq!(parsed.charged_seconds, 90);
        assert_eq!(parsed.power_deciwatts, 1500);
    }
    assert!(matches!(end_frame(0), Err(FrameError::Payload(_))));
    assert!(matches!(end_frame(9), Err(FrameError::Payload(_))));

    let mut legacy = end_frame(5).unwrap();
    legacy.data[41] = 0;
    assert!(platform::parse_end_report(&legacy).is_ok());
    legacy.data[41] = 9;
    assert!(matches!(
        platform::parse_end_report(&legacy),
        Err(FrameError::Payload(_))
    ));
    legacy.data[41] = 8;
    legacy.data[24] = 60;
    assert!(platform::parse_end_report(&legacy).is_err());
}

#[test]
fn heartbeat_setting_reply_maps_malformed_payload_to_diagnostic_code() {
    assert_eq!(
        platform::config_result(&frame(platform::HEARTBEAT_SETTING_REPLY, vec![0])),
        Some(0)
    );
    for rejected in [1_u8, 2, 0xff] {
        assert_eq!(
            platform::config_result(&frame(platform::HEARTBEAT_SETTING_REPLY, vec![rejected])),
            Some(1),
            "A7 非零单字节 {rejected:#x} 应判定为失败"
        );
    }
    for malformed in [vec![], vec![0, 0], vec![1, 0, 0]] {
        assert_eq!(
            platform::config_result(&frame(platform::HEARTBEAT_SETTING_REPLY, malformed.clone())),
            Some(0xff),
            "A7 畸形载荷 {malformed:?} 应返回诊断码 0xff"
        );
    }
}

#[test]
fn config_report_accepts_five_and_eight_tier_tables() {
    for length in [33, 42] {
        assert_eq!(
            platform::config_result(&frame(0xc6, vec![0x11; length])),
            Some(0),
            "C6 长度 {length}"
        );
    }
    for length in [0, 32, 34, 41, 43] {
        assert_eq!(
            platform::config_result(&frame(0xc6, vec![0x11; length])),
            Some(0xff),
            "C6 长度 {length}"
        );
    }
}

#[test]
fn parameter_volume_allows_zero_through_eight() {
    for volume in 0..=8 {
        let bytes = parameters(0, volume);
        assert!(Parameters::decode(&bytes).is_ok(), "音量 {volume} 应被接受");
    }
    assert_eq!(
        Parameters::decode(&parameters(4, 8))
            .unwrap()
            .table()
            .run_mode,
        4
    );
    assert_eq!(Parameters::decode(&parameters(5, 0)).err().unwrap().0, 1);
    assert_eq!(Parameters::decode(&parameters(0, 9)).err().unwrap().0, 2);
}

#[test]
fn offline_register_reply_decodes_all_zero_clock() {
    let offline = register_reply(&a1(1, [0; 6])).unwrap();
    assert_eq!(offline.status, 1);
    assert!(offline.server_time.is_none());

    assert!(matches!(
        register_reply(&a1(0, [0; 6])),
        Err(FrameError::Payload(_))
    ));
    // 离线但不是全零时仍校验月份。这里年份和日有值，月份为 0。
    assert!(matches!(
        register_reply(&a1(1, [0x24, 0x00, 0x15, 0x09, 0x30, 0x30])),
        Err(FrameError::Payload(_))
    ));

    let online = register_reply(&a1(0, [0x24, 0x03, 0x15, 0x09, 0x30, 0x30])).unwrap();
    let at = online.server_time.expect("在线 A1 含平台时间");
    assert_eq!(at.year(), 2024);
    assert_eq!(at.month(), Month::March);
    assert_eq!(at.day(), 15);
    assert_eq!((at.hour(), at.minute(), at.second()), (9, 30, 30));
    assert_eq!(at.offset().whole_hours(), 8);

    let mut wrong = a1(1, [0; 6]);
    wrong.command = 0xa0;
    assert!(register_reply(&wrong).is_err());
    wrong.command = 0xa1;
    wrong.data.pop();
    assert!(register_reply(&wrong).is_err());
}

fn a1(status: u8, clock: [u8; 6]) -> Frame {
    let mut data = vec![status];
    data.extend(clock);
    frame(0xa1, data)
}

fn parameters(mode: u8, volume: u8) -> [u8; 33] {
    let mut bytes = *Parameters::default().as_bytes();
    bytes[0] = mode;
    bytes[1] = volume;
    bytes
}

fn end_frame(band: u8) -> Result<Frame, FrameError> {
    let started_at = Date::from_calendar_date(2026, Month::November, 28)
        .unwrap()
        .with_hms(15, 59, 50)
        .unwrap()
        .assume_utc();
    charge_end(&ChargeEndReport {
        meter: PortMeter {
            port: 1,
            remaining_seconds: 30,
            charged_seconds: 90,
            remaining_wh: 0,
            charged_wh: 3,
            power_deciwatts: 1500,
        },
        order: [0x00, 0x12, 0x34, 0x56, 0x78, 0x90, 0x12, 0x34],
        started_at,
        ended_at: started_at + Duration::seconds(90),
        mode: 0,
        consumer: 2,
        card: 0,
        reason: 7,
        amount_cents: 0,
        band,
    })
}
