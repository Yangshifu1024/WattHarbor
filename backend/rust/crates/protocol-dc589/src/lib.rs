//! DC589 字节协议。TCP 分帧适配由 `tcp` feature 提供。

/// DC589 设备支持的最大充电端口数。
pub const MAX_PORT_COUNT: u8 = 20;

mod cards;
mod charge;
mod config;
mod connection;
mod fault;
mod frame;
pub mod platform;
mod port;

pub use cards::{
    CARD_BALANCE_REPLY, CARD_DENIED, CardStatusReply, card_balance_query, card_status_reply,
    card_swipe,
};
pub use charge::{
    CHARGE_END_ACK, ChargeEndReport, ChargingBandReport, PortMeter, START_CHARGE, STOP_CHARGE,
    StartCommand, charge_end, charge_end_ack, charging_band, start_command, start_reply,
    stop_command, stop_reply,
};
pub use config::{
    ConfigRejected, ConfigTable, POWER_CONTROL, POWER_CONTROL_FAILURE, Parameters, READ_CONFIG,
    SET_CONFIG, config_ack, config_report, config_request, power_control_reply,
};
pub use connection::{ALL_PORTS_QUERY, all_ports_reply};
pub use connection::{
    DeviceIdentity, DeviceTelemetry, HEARTBEAT_ACK, HEARTBEAT_SETTING, HeartbeatSetting,
    RegisterReply, TIME_REPLY, heartbeat_ack, heartbeat_setting, heartbeat_setting_reply,
    idle_heartbeat, port_heartbeats, port_heartbeats_with_telemetry, register, register_reply,
    time_reply, time_request,
};
pub use connection::{REMOTE_CONTROL, reboot_requested};
pub use fault::{
    FAULT, FAULT_ACK, alert_description, alert_recovered, fault_ack, fault_port, fault_report,
};
pub use frame::{Frame, FrameError, decode, encode};
pub use port::{
    LOCAL_START, LOCAL_START_ACK, PortChargeReport, SINGLE_PORT_QUERY, local_start_ack,
    local_start_port, local_start_report, single_port_reply,
};

#[cfg(feature = "tcp")]
mod codec;
#[cfg(feature = "tcp")]
pub use codec::{Codec, CodecError};
