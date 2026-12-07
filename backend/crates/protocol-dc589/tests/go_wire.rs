use protocol_dc589::platform;
use protocol_dc589::{
    ChargeEndReport, DeviceIdentity, DeviceTelemetry, Frame, FrameError, PortMeter,
    card_balance_query, card_status_reply, card_swipe, charge_end, charge_end_ack, decode, encode,
    fault_ack, fault_report, heartbeat_ack, heartbeat_setting, heartbeat_setting_reply,
    idle_heartbeat, port_heartbeats, port_heartbeats_with_telemetry, register, register_reply,
    start_command, start_reply, stop_command, stop_reply, time_reply, time_request,
};
use protocol_dc589::{ChargingBandReport, charging_band};
use protocol_dc589::{
    ConfigTable, Parameters, config_ack, config_report, config_request, power_control_reply,
};
use protocol_dc589::{PortChargeReport, all_ports_reply, single_port_reply};
use time::{Date, Duration, Month};

// 由现有 Go DC589 Build* 和 Encode 生成，注册帧同时来自协议规范。
// 平台时间使用 2026-11-28 13:30:00 UTC，A1/A6/A7 会话固定为 010203040506。
const REGISTER: &str = "EE35A00000000000005348240514082652534831304850303153483130535030326B000863121077410587898604041018C0013999111E";
const REGISTER_REPLY: &str = "EE0FA101020304050600261128213000A7";
const HEARTBEAT: &str = "EE21A4000000000000534824051408265208631210774105871100DC004B020000008E";
const HEARTBEAT_ACK: &str = "EE09A500000000000001AD";
const HEARTBEAT_SETTING: &str = "EE0BA60102030405063C000197";
const HEARTBEAT_SETTING_REPLY: &str = "EE09A701020304050600A9";
const TIME_REQUEST: &str = "EE0EA8000000000000000000000000A6";
const TIME_REPLY: &str = "EE0EA9000000000000261128213000A9";
const STOP: &str = "EE09B900000000000005B5";

/// 将静态十六进制夹具转换为字节，夹具格式错误时使测试失败。
fn wire(hex: &str) -> Vec<u8> {
    assert!(hex.len().is_multiple_of(2));
    (0..hex.len())
        .step_by(2)
        .map(|offset| u8::from_str_radix(&hex[offset..offset + 2], 16).unwrap())
        .collect()
}

#[test]
fn platform_registration_heartbeat_and_clock_match_go() {
    let mut register = decode(&wire(REGISTER)).unwrap();
    let identity = platform::parse_registration(&register).unwrap();
    assert_eq!(identity.board_id, "5348240514082652");
    assert_eq!(identity.hardware_version, *b"SH10HP01");
    assert_eq!(identity.software_id, *b"SH10SP02");
    assert_eq!(identity.software_version, 107);
    assert_eq!(identity.module_id, "0863121077410587");
    assert_eq!(identity.sim, "898604041018C0013999");
    assert_eq!(identity.signal, 17);
    register.data[0] = 0x0a;
    assert!(platform::parse_registration(&register).is_err());

    let mut heartbeat = decode(&wire(HEARTBEAT)).unwrap();
    let sample = platform::parse_heartbeat(&heartbeat).unwrap();
    assert_eq!(sample.board_id, identity.board_id);
    assert_eq!(sample.module_id, identity.module_id);
    assert_eq!(sample.signal, 17);
    let telemetry = sample.telemetry.unwrap();
    assert_eq!(telemetry.device, DeviceTelemetry::default());
    assert_eq!(telemetry.port_states, [0, 0]);
    assert_eq!(telemetry.charging_port_count, 0);
    assert!(telemetry.meters.is_empty());
    heartbeat.data.truncate(17);
    assert!(
        platform::parse_heartbeat(&heartbeat)
            .unwrap()
            .telemetry
            .is_none()
    );
    heartbeat.data.pop();
    assert!(platform::parse_heartbeat(&heartbeat).is_err());

    let instant = Date::from_calendar_date(2026, Month::November, 28)
        .unwrap()
        .with_hms(13, 30, 0)
        .unwrap()
        .assume_utc();
    let session = [1, 2, 3, 4, 5, 6];
    for (frame, hex) in [
        (
            platform::registration_reply(session, instant).unwrap(),
            REGISTER_REPLY,
        ),
        (platform::heartbeat_reply([0; 6]), HEARTBEAT_ACK),
        (
            platform::set_heartbeat(session, 60, true).unwrap(),
            HEARTBEAT_SETTING,
        ),
        (platform::clock_reply([0; 6], instant).unwrap(), TIME_REPLY),
    ] {
        assert_eq!(encode(&frame).unwrap(), wire(hex));
    }
    assert!(platform::set_heartbeat(session, 0, false).is_err());
    let mut reply = decode(&wire(HEARTBEAT_SETTING_REPLY)).unwrap();
    assert!(platform::heartbeat_setting_accepted(&reply).unwrap());
    reply.data[0] = 13;
    assert!(!platform::heartbeat_setting_accepted(&reply).unwrap());
    reply.data.push(0);
    assert!(platform::heartbeat_setting_accepted(&reply).is_err());
}

#[test]
fn platform_preserves_heartbeat_fragments_and_checks_field_bounds() {
    let identity = DeviceIdentity {
        board_id: "0000000000000012",
        hardware_version: "TESTHW01",
        software_id: "TESTSW01",
        software_version: 19,
        module_id: "00abcdef00000000",
        sim: "01234567890123456789",
        signal: 4,
    };
    let device = DeviceTelemetry {
        status: 5,
        voltage_v: 260,
        temperature_c: -4,
    };
    let meters: Vec<_> = (1..=11)
        .map(|port| PortMeter {
            port,
            remaining_seconds: 613,
            charged_seconds: 395,
            remaining_wh: 303,
            charged_wh: 398,
            power_deciwatts: 1333,
        })
        .collect();
    let frames = port_heartbeats_with_telemetry(&identity, device, &[1; 12], &meters).unwrap();
    for (frame, expected) in frames.iter().zip(meters.chunks(10)) {
        let heartbeat = platform::parse_heartbeat(frame).unwrap();
        assert_eq!(heartbeat.board_id, identity.board_id);
        assert_eq!(heartbeat.module_id, "00ABCDEF00000000");
        let telemetry = heartbeat.telemetry.unwrap();
        assert_eq!(telemetry.device, device);
        assert_eq!(telemetry.port_states, [1; 12]);
        assert_eq!(telemetry.charging_port_count, 11);
        assert_eq!(telemetry.meters, expected);
    }
    let first_meter = 23 + 12;
    for (index, value) in [
        (21, 65),
        (22 + 12, 9),
        (22 + 12, 13),
        (first_meter, 0),
        (first_meter, 13),
        (first_meter + 3, 60),
        (first_meter + 6, 60),
        (first_meter + 13, 1),
    ] {
        let mut bad = frames[0].clone();
        bad.data[index] = value;
        assert!(
            platform::parse_heartbeat(&bad).is_err(),
            "错误字段偏移 {index}"
        );
    }
    let mut truncated = frames[1].clone();
    truncated.data.pop();
    assert!(platform::parse_heartbeat(&truncated).is_err());
}

#[test]
fn online_card_requests_and_replies_match_go() {
    let card = 17564161;
    assert_eq!(
        encode(&card_swipe(2, card, 10).unwrap()).unwrap(),
        wire("EE12B60000000000000201020C010A00000000A2")
    );
    assert_eq!(
        encode(&card_balance_query(card).unwrap()).unwrap(),
        wire("EE0DD00000000000000001020C01D3")
    );
    let swipe = platform::parse_card_swipe(
        &decode(&wire("EE12B60000000000000201020C010A00000000A2")).unwrap(),
    )
    .unwrap();
    assert_eq!((swipe.port, swipe.number), (2, card));
    let balance = decode(&wire("EE0DD00000000000000001020C01D3")).unwrap();
    assert_eq!(platform::parse_card_balance(&balance), Ok(card));
    assert_eq!(
        encode(&platform::card_balance_reply([0; 6], card, false, 100).unwrap()).unwrap(),
        wire("EE0FD10000000000000001020C016400B4")
    );
    assert_eq!(
        encode(&platform::card_denied_reply([0; 6], card, true, 88).unwrap()).unwrap(),
        wire("EE11BD0000000000000101020C0100000000A3")
    );
    for (hex, valid, balance, denied) in [
        ("EE0FD10000000000000001020C016400B4", true, 100, false),
        ("EE11BD0000000000000001020C0158000000FA", true, 88, true),
        ("EE11BD0000000000000101020C0100000000A3", false, 0, true),
    ] {
        let frame = decode(&wire(hex)).unwrap();
        let reply = card_status_reply(&frame).unwrap();
        assert_eq!(
            (reply.card, reply.valid, reply.balance_tenths, reply.denied),
            (card, valid, balance, denied)
        );
    }
    assert!(card_swipe(2, 0, 10).is_err());
    assert!(card_swipe(2, card, 251).is_err());
    assert!(card_balance_query(0).is_err());
    let mut bad = decode(&wire("EE0FD10000000000000001020C016400B4")).unwrap();
    bad.data[0] = 2;
    assert!(card_status_reply(&bad).is_err());
    bad.data.pop();
    assert!(card_status_reply(&bad).is_err());
}

#[test]
fn platform_fault_acknowledges_go_and_preserves_extension_codes() {
    let mut frame = decode(&wire("EE0DC0000000000000FFAA82E700FD")).unwrap();
    let fault = platform::parse_fault(&frame).unwrap();
    assert_eq!((fault.port, fault.code), (0xff, 0xaa));
    assert_eq!(
        encode(&platform::fault_reply(frame.session, fault.port)).unwrap(),
        wire("EE0AC100000000000000FF34")
    );
    frame.session = [7; 6];
    frame.data[1] = 241;
    assert_eq!(platform::parse_fault(&frame).unwrap().code, 241);
    let reply = platform::fault_reply(frame.session, fault.port);
    assert_eq!(reply.session, [7; 6]);
    frame.data.pop();
    assert!(platform::parse_fault(&frame).is_err());
}

#[test]
fn platform_charge_end_decodes_go_overlap_at_midnight() {
    let mut end = decode(&wire("EE34BB0000000000000101001234567890123426112823595026112900012000001E0001001E02000003000000000000000702DC05E7")).unwrap();
    let report = platform::parse_end_report(&end).unwrap();
    assert_eq!(report.order, "0012345678901234");
    assert_eq!(
        (
            report.charged_seconds,
            report.charged_wh,
            report.power_deciwatts
        ),
        (90, 3, 1500)
    );
    assert_eq!(report.ended_at - report.started_at, Duration::seconds(90));
    assert_eq!(report.started_at.offset().whole_hours(), 8);
    assert_eq!(
        encode(&platform::end_report_reply(end.session, report.port)).unwrap(),
        wire("EE0ABC0000000000000001B7")
    );
    end.data[2] = 0xf0;
    assert!(platform::parse_end_report(&end).is_err());
}

#[test]
fn five_tier_config_round_trips_go_wire_bytes() {
    let read = decode(&wire("EE09C501020304050600CB")).unwrap();
    assert_eq!(
        encode(&config_report(&read, &Parameters::default()).unwrap()).unwrap(),
        wire(
            "EE29C601020304050600043C003C000A00E803D007B80BA00F8813646464646400320008072C01B82250E3"
        )
    );
    let mut set = decode(&wire(
        "EE29C301020304050600023C003C000F00E903D007B80BA00F8813646464646400320008079001D2045F1B",
    ))
    .unwrap();
    let parameters = Parameters::decode(&set.data).unwrap();
    let table = parameters.table();
    assert_eq!(
        (
            table.card_amount_cents,
            table.temperature_guard,
            table.remove_seconds
        ),
        (150, 95, 400)
    );
    assert_eq!(table.tier_watts[0], 100);
    assert_eq!(
        encode(&config_report(&read, &parameters).unwrap()).unwrap(),
        wire(
            "EE29C601020304050600023C003C000F00E903D007B80BA00F8813646464646400320008079001D2045F1E"
        )
    );
    set.data[32] = 49;
    let code = Parameters::decode(&set.data).err().unwrap().0;
    assert_eq!(
        encode(&config_ack(set.session, code)).unwrap(),
        wire("EE09C40102030405060DC7")
    );
    assert_eq!(
        encode(&config_request()).unwrap(),
        wire("EE09C700000000000000CE")
    );
    assert!(
        Parameters::from_table(ConfigTable {
            tier_watts: [u16::MAX, 200, 300, 400, 500],
            ..ConfigTable::default()
        })
        .is_err()
    );
}

#[test]
fn removal_power_control_matches_go_wire_replies() {
    let mut set = decode(&wire("EE0EE001020304050601007D00000095")).unwrap();
    let query = decode(&wire("EE0EE0010203040506000000000000E9")).unwrap();
    let (reply, value) = power_control_reply(&set, 0).unwrap();
    assert_eq!(value, Some(125));
    assert_eq!(
        encode(&reply).unwrap(),
        wire("EE0EE101020304050601007D00000094")
    );
    let (reply, value) = power_control_reply(&query, 125).unwrap();
    assert_eq!(value, None);
    assert_eq!(
        encode(&reply).unwrap(),
        wire("EE0EE101020304050600007D00000095")
    );
    set.data[2..4].copy_from_slice(&0xfff1_u16.to_le_bytes());
    let (reply, value) = power_control_reply(&set, 125).unwrap();
    assert_eq!(value, None);
    assert_eq!(reply.data, [2, 0, 0xf1, 0xff, 0, 0]);
    set.data.pop();
    assert!(power_control_reply(&set, 125).is_err());
}

#[test]
fn band_report_matches_go_encoder() {
    let mut report = ChargingBandReport {
        port: 1,
        band_before: 1,
        band_after: 2,
        minutes_before: 100,
        minutes_after: 90,
        power_deciwatts: 2000,
    };
    let raw = wire("EE11C2000000000000010164005A0002D00738");
    assert_eq!(encode(&charging_band(&report).unwrap()).unwrap(), raw);
    let mut frame = decode(&raw).unwrap();
    assert_eq!(
        platform::band_meter(&frame).unwrap(),
        PortMeter {
            port: 1,
            remaining_seconds: 5400,
            charged_seconds: 0,
            remaining_wh: 0,
            charged_wh: 0,
            power_deciwatts: 2000,
        }
    );
    frame.data[0] = 0;
    assert!(platform::band_meter(&frame).is_err());
    report.band_after = 6;
    assert!(charging_band(&report).is_err());
}

#[test]
fn platform_notice_result_codes_match_go_adapter() {
    let mut remote = Frame {
        command: 0xa3,
        session: [0; 6],
        data: vec![0x12, 0x34],
    };
    assert_eq!(platform::remote_result(&remote).unwrap(), 0x34);
    assert_eq!(platform::config_result(&remote), None);
    remote.data.pop();
    assert!(platform::remote_result(&remote).is_err());

    let cases: &[(u8, &[u8], u8)] = &[
        (0xa7, &[0], 0),
        (0xa7, &[1], 1),
        (0xa7, &[2], 1),
        (0xa7, &[], 255),
        (0xa7, &[0, 0], 255),
        (0xc4, &[7], 7),
        (0xc4, &[], 255),
        (0xc6, &[0; 33], 0),
        (0xc6, &[0; 32], 255),
        (0xe1, &[0, 0, 125, 0, 0, 0], 0),
        (0xe1, &[0, 0, 0xf1, 0xff, 0, 0], 1),
        (0xe1, &[2, 1, 0, 0, 1, 0], 1),
        (0xe1, &[1, 1, 125, 0, 0, 0], 255),
    ];
    for &(command, data, expected) in cases {
        assert_eq!(
            platform::config_result(&Frame {
                command,
                session: [0; 6],
                data: data.to_vec()
            }),
            Some(expected),
            "{command:#x} {data:?}"
        );
    }
}

#[test]
fn diagnostic_port_reports_preserve_go_payload_layout() {
    let query = Frame {
        command: 0xb0,
        session: [1; 6],
        data: vec![0],
    };
    let meters: Vec<_> = (1..=11)
        .map(|port| PortMeter {
            port,
            remaining_seconds: 6000,
            charged_seconds: 600,
            remaining_wh: 0,
            charged_wh: 10,
            power_deciwatts: 1000,
        })
        .collect();
    let reports = all_ports_reply(&query, DeviceTelemetry::default(), &[1; 11], &meters).unwrap();
    assert_eq!(reports.len(), 2);
    for report in &reports {
        assert_eq!(report.command, 0xb1);
        assert_eq!(report.session, query.session);
        assert_eq!(&report.data[..5], &[0, 220, 0, 75, 11]);
        assert_eq!(report.data[16], 11);
    }
    assert_eq!(reports[1].data[17], 11);

    let started_at = Date::from_calendar_date(2024, Month::August, 28)
        .unwrap()
        .with_hms(2, 0, 0)
        .unwrap()
        .assume_utc();
    let single = single_port_reply(
        [0; 6],
        1,
        1,
        Some(&PortChargeReport {
            meter: meters[0].clone(),
            order: [0; 8],
            started_at,
            mode: 0,
            consumer: 2,
            band: 1,
            debit_tenths: 0,
            card: 0,
        }),
    )
    .unwrap();
    assert_eq!(
        encode(&single).unwrap(),
        wire(
            "EE2CB300000000000001010000000000000000240828100000640000000A00000200000A00E80300000000000006"
        )
    );
}

/// 构造标准注册样本的设备参数，SIM 包含厂商允许的十六进制字符。
fn identity() -> DeviceIdentity<'static> {
    DeviceIdentity {
        board_id: "5348240514082652",
        hardware_version: "SH10HP01",
        software_id: "SH10SP02",
        software_version: 107,
        module_id: "0863121077410587",
        sim: "898604041018C0013999",
        signal: 17,
    }
}

#[test]
fn device_frames_match_go() {
    let identity = identity();
    assert_eq!(
        encode(&register(&identity).unwrap()).unwrap(),
        wire(REGISTER)
    );
    assert_eq!(
        encode(&idle_heartbeat(&identity, Some(2)).unwrap()).unwrap(),
        wire(HEARTBEAT)
    );
    assert_eq!(encode(&time_request()).unwrap(), wire(TIME_REQUEST));

    let setting = decode(&wire(HEARTBEAT_SETTING)).unwrap();
    let parsed = heartbeat_setting(&setting).unwrap();
    assert_eq!(parsed.seconds, 60);
    assert!(parsed.port_status);
    let reply = heartbeat_setting_reply(setting.session, &parsed);
    assert_eq!(encode(&reply).unwrap(), wire(HEARTBEAT_SETTING_REPLY));
}

#[test]
fn parses_go_register_heartbeat_and_time_replies() {
    let registration = decode(&wire(REGISTER_REPLY)).unwrap();
    let reply = register_reply(&registration).unwrap();
    assert_eq!(registration.session, [1, 2, 3, 4, 5, 6]);
    assert_eq!(reply.status, 0);
    let server_time = reply.server_time.expect("在线 A1 含平台时间");
    assert_eq!(
        server_time.to_calendar_date(),
        (2026, time::Month::November, 28)
    );
    assert_eq!(server_time.to_hms(), (21, 30, 0));
    assert_eq!(server_time.offset().whole_seconds(), 8 * 3600);
    assert_eq!(
        time_reply(&decode(&wire(TIME_REPLY)).unwrap()).unwrap(),
        server_time
    );
    assert!(heartbeat_ack(&decode(&wire(HEARTBEAT_ACK)).unwrap()).is_ok());
}

#[test]
fn bcd_preserves_board_leading_zero_and_rejects_non_decimal_or_invalid_date() {
    let mut identity = identity();
    identity.board_id = "0000000000000001";
    assert_eq!(
        &register(&identity).unwrap().data[..8],
        &[0, 0, 0, 0, 0, 0, 0, 1]
    );
    identity.board_id = "000000000000000a";
    assert!(matches!(register(&identity), Err(FrameError::Payload(_))));

    let mut frame = decode(&wire(TIME_REPLY)).unwrap();
    frame.data[1] = 0x02;
    frame.data[2] = 0x30;
    assert!(matches!(time_reply(&frame), Err(FrameError::Payload(_))));
    frame.data[1] = 0x1a;
    assert!(matches!(time_reply(&frame), Err(FrameError::Payload(_))));
}

#[test]
fn validates_frame_bounds_and_checksum() {
    let mut raw = wire(STOP);
    let frame = decode(&raw).unwrap();
    assert_eq!(frame.command, 0xb9);
    assert_eq!(frame.data, [5]);
    assert_eq!(encode(&frame).unwrap(), raw);

    *raw.last_mut().unwrap() ^= 1;
    assert_eq!(decode(&raw), Err(FrameError::Checksum));
    raw[1] = 8;
    assert_eq!(decode(&raw), Err(FrameError::Length));
    raw[0] = 0xff;
    assert_eq!(decode(&raw), Err(FrameError::Header));

    let mut largest = Frame {
        command: 0xb9,
        session: [1, 2, 3, 4, 5, 6],
        data: vec![13; 247],
    };
    let raw = encode(&largest).unwrap();
    assert_eq!(raw.len(), 257);
    assert_eq!(decode(&raw).unwrap(), largest);
    largest.data.push(0);
    assert_eq!(encode(&largest), Err(FrameError::Length));
}

#[test]
fn charging_frames_match_go_across_midnight() {
    let start = decode(&wire(
        "EE1BB70102030405060100123456789012340002020000000000000014",
    ))
    .unwrap();
    let command = start_command(&start).unwrap();
    assert_eq!(
        platform::start_frame(start.session, &command).unwrap(),
        start
    );
    assert_eq!(
        (
            command.port,
            command.quantity,
            command.mode,
            command.consumer
        ),
        (1, 2, 0, 2)
    );
    assert_eq!(
        encode(&start_reply(start.session, 0, 1)).unwrap(),
        wire("EE0AB80102030405060001B4")
    );
    let stop = decode(&wire("EE09B901020304050601B6")).unwrap();
    assert_eq!(stop_command(&stop), Ok(1));
    assert_eq!(platform::stop_frame(stop.session, 1).unwrap(), stop);
    assert_eq!(
        encode(&stop_reply(stop.session, 0x10, 1)).unwrap(),
        wire("EE0ABA0102030405061001A6")
    );

    let meter = PortMeter {
        port: 1,
        remaining_seconds: 30,
        charged_seconds: 90,
        remaining_wh: 0,
        charged_wh: 3,
        power_deciwatts: 1500,
    };
    let frames = port_heartbeats(&identity(), &[1, 0], std::slice::from_ref(&meter)).unwrap();
    assert_eq!(frames.len(), 1);
    assert_eq!(
        encode(&frames[0]).unwrap(),
        wire(
            "EE2EA4000000000000534824051408265208631210774105871100DC004B020100010100001E01001E00000300DC055B"
        )
    );
    let started_at = Date::from_calendar_date(2026, Month::November, 28)
        .unwrap()
        .with_hms(15, 59, 50)
        .unwrap()
        .assume_utc();
    let report = charge_end(&ChargeEndReport {
        meter,
        order: command.order,
        started_at,
        ended_at: started_at + Duration::seconds(90),
        mode: command.mode,
        consumer: command.consumer,
        card: command.card,
        reason: 7,
        amount_cents: 0,
        band: 2,
    })
    .unwrap();
    assert_eq!(
        encode(&report).unwrap(),
        wire(
            "EE34BB0000000000000101001234567890123426112823595026112900012000001E0001001E02000003000000000000000702DC05E7"
        )
    );
    assert_eq!(
        charge_end_ack(&decode(&wire("EE0ABC0000000000000001B7")).unwrap()),
        Some(1)
    );
}

#[test]
fn heartbeat_fragments_keep_total_count_and_separate_port_samples() {
    let meters: Vec<_> = (1..=11)
        .map(|port| PortMeter {
            port,
            remaining_seconds: 20,
            charged_seconds: 10,
            remaining_wh: 0,
            charged_wh: 0,
            power_deciwatts: 1500,
        })
        .collect();
    let frames = port_heartbeats(&identity(), &[1; 11], &meters).unwrap();
    assert_eq!(frames.len(), 2);
    assert_eq!(frames[0].data.len(), 34 + 130);
    assert_eq!(frames[1].data.len(), 34 + 13);
    for frame in &frames {
        assert_eq!(frame.data[33], 11);
        assert!(encode(frame).is_ok());
    }
    assert_eq!(frames[0].data[34], 1);
    assert_eq!(frames[1].data[34], 11);
}

#[test]
fn sensor_heartbeat_and_fault_follow_go_wire_format() {
    let device = DeviceTelemetry {
        status: 2,
        voltage_v: 231,
        temperature_c: 80,
    };
    let heartbeat = port_heartbeats_with_telemetry(&identity(), device, &[3, 0], &[]).unwrap();
    assert_eq!(
        encode(&heartbeat[0]).unwrap(),
        wire("EE21A4000000000000534824051408265208631210774105871102E70082020300007D")
    );
    for (port, code, expected) in [
        (0xff, 0xaa, "EE0DC0000000000000FFAA82E700FD"),
        (0xff, 0xbb, "EE0DC0000000000000FFBB82E700EC"),
        (1, 3, "EE0DC0000000000000010382E700AA"),
    ] {
        assert_eq!(
            encode(&fault_report(port, code, 80, 231).unwrap()).unwrap(),
            wire(expected)
        );
    }
    assert_eq!(
        fault_ack(&decode(&wire("EE0AC100000000000000FF34")).unwrap()),
        Some(0xff)
    );
    assert_eq!(
        fault_ack(&decode(&wire("EE0AC10000000000000001CA")).unwrap()),
        Some(1)
    );
    assert!(fault_report(1, 3, 206, 231).is_err());
}

#[cfg(feature = "tcp")]
mod tcp {
    use std::io::ErrorKind;

    use bytes::BytesMut;
    use protocol_dc589::{Codec, CodecError};
    use tokio_util::codec::{Decoder, Encoder};

    use super::{REGISTER, STOP, decode, wire};

    #[test]
    fn buffers_each_possible_short_read_and_leaves_next_frame() {
        let registration = wire(REGISTER);
        let stop = wire(STOP);
        for split in 0..registration.len() {
            let mut codec = Codec;
            let mut input = BytesMut::from(&registration[..split]);
            assert!(codec.decode(&mut input).unwrap().is_none(), "split={split}");
            input.extend_from_slice(&registration[split..]);
            input.extend_from_slice(&stop);

            let frame = codec.decode(&mut input).unwrap().unwrap();
            assert_eq!(frame, decode(&registration).unwrap());
            assert_eq!(input.as_ref(), stop);
            assert_eq!(
                codec.decode(&mut input).unwrap().unwrap(),
                decode(&stop).unwrap()
            );
            assert!(codec.decode_eof(&mut input).unwrap().is_none());

            codec.encode(frame, &mut input).unwrap();
            assert_eq!(input.as_ref(), registration);
        }
    }

    #[test]
    fn reports_truncated_connection_and_rejects_bad_prefix() {
        let mut codec = Codec;
        let mut partial = BytesMut::from(&wire(STOP)[..5]);
        assert!(
            matches!(codec.decode_eof(&mut partial), Err(CodecError::Io(e)) if e.kind() == ErrorKind::UnexpectedEof)
        );
        let mut bad_prefix = BytesMut::from(&[0, 8][..]);
        assert!(matches!(
            codec.decode(&mut bad_prefix),
            Err(CodecError::Frame(_))
        ));
    }
}
