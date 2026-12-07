use crate::{Frame, FrameError};

/// 平台下发五档本地参数表的 C3。
pub const SET_CONFIG: u8 = 0xc3;
/// 平台请求读取参数表的 C5。
pub const READ_CONFIG: u8 = 0xc5;
/// 平台查询或设置移除检测功率的 E0。
pub const POWER_CONTROL: u8 = 0xe0;
/// E1 的失败标记，占两字节。
pub const POWER_CONTROL_FAILURE: u16 = 0xfff1;

/// 本地控制及 Go 快照使用的配置视图。
#[derive(Clone, Copy)]
#[cfg_attr(feature = "serde", derive(serde::Deserialize, serde::Serialize))]
#[cfg_attr(feature = "serde", serde(rename_all = "PascalCase"))]
pub struct ConfigTable {
    /// 0–2 表示时间类或免费模式，3–4 表示电量类模式。
    pub run_mode: u8,
    /// 投币额度，单位按模式为分钟或 0.01 kWh。
    pub local_coin_time: u16,
    /// 刷卡额度，单位按模式为分钟或 0.01 kWh。
    pub local_card_time: u16,
    /// B6 本地申报金额，单位分，须是 10 分的整数倍。
    pub card_amount_cents: u16,
    /// 刷卡退款开关，0 关闭，1 开启。
    pub card_refund: u8,
    /// 五档功率上限，单位 W，零表示未配置该档。
    pub tier_watts: [u16; 5],
    /// 五档折扣百分比。第一档固定为 100。
    pub tier_ratio_percent: [u8; 5],
    /// 充满自停开关，0 关闭，1 开启。
    pub stop_when_full: u8,
    /// 浮充功率，单位 0.1 W。
    pub float_deci_watts: u16,
    /// 浮充判定时长，单位秒。
    pub float_seconds: u16,
    /// 充电器移除检查时长，单位秒。
    pub remove_seconds: u16,
    /// 高温保护阈值，单位 °C，0xff 表示关闭。
    pub temperature_guard: u8,
}

impl Default for ConfigTable {
    fn default() -> Self {
        Self {
            run_mode: 0,
            local_coin_time: 60,
            local_card_time: 60,
            card_amount_cents: 100,
            card_refund: 0,
            tier_watts: [100, 200, 300, 400, 500],
            tier_ratio_percent: [100; 5],
            stop_when_full: 0,
            float_deci_watts: 50,
            float_seconds: 1800,
            remove_seconds: 300,
            temperature_guard: 80,
        }
    }
}

/// 固件根据首个非法字段返回的 C4 错误码。
#[derive(Debug, thiserror::Error)]
#[error("参数表被拒绝（C4 错误码 {0}）")]
pub struct ConfigRejected(pub u8);

/// 已校验的 33 字节五档参数表。保留音量、密码及 0.1 W 精度供 C6 回显。
#[derive(Clone, Copy)]
pub struct Parameters([u8; 33]);

impl Default for Parameters {
    fn default() -> Self {
        Self::from_table(ConfigTable::default()).expect("模拟器出厂参数有效")
    }
}

impl Parameters {
    /// 从 Go 兼容视图编码本地参数，使用出厂音量、面板密码和第一档比例。
    pub fn from_table(table: ConfigTable) -> Result<Self, ConfigRejected> {
        if table.card_amount_cents > 2500 || !table.card_amount_cents.is_multiple_of(10) {
            return Err(ConfigRejected(5));
        }
        if table.tier_watts.iter().any(|&watts| watts > 999) {
            return Err(ConfigRejected(7));
        }
        let mut bytes = [0; 33];
        bytes[0] = table.run_mode;
        bytes[1] = 4;
        bytes[2..4].copy_from_slice(&table.local_coin_time.to_le_bytes());
        bytes[4..6].copy_from_slice(&table.local_card_time.to_le_bytes());
        bytes[6] = (table.card_amount_cents / 10) as u8;
        bytes[7] = table.card_refund;
        for (index, watts) in table.tier_watts.into_iter().enumerate() {
            bytes[8 + index * 2..10 + index * 2].copy_from_slice(&(watts * 10).to_le_bytes());
        }
        bytes[18..23].copy_from_slice(&table.tier_ratio_percent);
        bytes[18] = 100;
        bytes[23] = table.stop_when_full;
        bytes[24..26].copy_from_slice(&table.float_deci_watts.to_le_bytes());
        bytes[26..28].copy_from_slice(&table.float_seconds.to_le_bytes());
        bytes[28..30].copy_from_slice(&table.remove_seconds.to_le_bytes());
        bytes[30..32].copy_from_slice(&8888_u16.to_le_bytes());
        bytes[32] = table.temperature_guard;
        Self::decode(&bytes)
    }

    /// 校验五档表。运行模式须为 0 至 4，音量须为 0 至 8（0 表示关闭喇叭）。
    /// 其余字段的检查顺序和范围沿用现有 Go 模拟板的 C4 行为，首个越界字段返回对应错误码。
    pub fn decode(data: &[u8]) -> Result<Self, ConfigRejected> {
        let bytes = <[u8; 33]>::try_from(data).map_err(|_| ConfigRejected(1))?;
        let code = match &bytes {
            d if d[0] > 4 => 1,
            d if d[1] > 8 => 2,
            d if word(d, 2) > 999 => 3,
            d if word(d, 4) > 999 => 4,
            d if d[6] > 250 => 5,
            d if d[7] > 1 => 6,
            _ => 0,
        };
        if code != 0 {
            return Err(ConfigRejected(code));
        }
        let mut previous = 0;
        for index in 0..5 {
            let power = word(&bytes, 8 + index * 2);
            if power > 9990 || (power != 0 && power <= previous) {
                return Err(ConfigRejected(7));
            }
            if power != 0 {
                previous = power;
            }
            let ratio = bytes[18 + index];
            if (index == 0 && ratio != 100) || (power != 0 && !(1..=100).contains(&ratio)) {
                return Err(ConfigRejected(8));
            }
        }
        match &bytes {
            d if d[23] > 1 => Err(ConfigRejected(9)),
            d if !(10..=500).contains(&word(d, 24)) => Err(ConfigRejected(10)),
            d if !(120..=10800).contains(&word(d, 26)) => Err(ConfigRejected(11)),
            d if !(5..=3600).contains(&word(d, 28)) => Err(ConfigRejected(12)),
            d if !matches!(d[32], 50..=100 | 0xff) => Err(ConfigRejected(13)),
            _ => Ok(Self(bytes)),
        }
    }

    /// 返回 C6 原始载荷，保留无法在 Go JSON 视图中表示的字段。
    pub fn as_bytes(&self) -> &[u8; 33] {
        &self.0
    }

    /// 公开 Go 兼容视图。各档功率向下取整到 W，原始值仍用于 C6。
    pub fn table(&self) -> ConfigTable {
        let d = &self.0;
        ConfigTable {
            run_mode: d[0],
            local_coin_time: word(d, 2),
            local_card_time: word(d, 4),
            card_amount_cents: u16::from(d[6]) * 10,
            card_refund: d[7],
            tier_watts: std::array::from_fn(|index| word(d, 8 + index * 2) / 10),
            tier_ratio_percent: [d[18], d[19], d[20], d[21], d[22]],
            stop_when_full: d[23],
            float_deci_watts: word(d, 24),
            float_seconds: word(d, 26),
            remove_seconds: word(d, 28),
            temperature_guard: d[32],
        }
    }
}

/// 编码与 C3 同会话的结果。0 表示配置已应用。
pub fn config_ack(session: [u8; 6], code: u8) -> Frame {
    Frame {
        command: 0xc4,
        session,
        data: vec![code],
    }
}

/// 合法 C5 请求的 C6 应答。接受旧固件的空载荷或标准的单字节 0。
pub fn config_report(request: &Frame, parameters: &Parameters) -> Option<Frame> {
    (request.command == READ_CONFIG && matches!(request.data.as_slice(), [] | [0])).then(|| Frame {
        command: 0xc6,
        session: request.session,
        data: parameters.as_bytes().to_vec(),
    })
}

/// 编码供旧固件场景手动发送的零会话 C7。
pub fn config_request() -> Frame {
    Frame {
        command: 0xc7,
        session: [0; 6],
        data: vec![0],
    }
}

/// 回应 E0。有效设置返回新阈值供调用方先保存，查询和拒绝不产生写入。
/// 保留 Go 设备行为，长度不符返回错误，非法操作返回 E1 失败标记。
pub fn power_control_reply(
    frame: &Frame,
    current: u16,
) -> Result<(Frame, Option<u16>), FrameError> {
    if frame.command != POWER_CONTROL || frame.data.len() != 6 {
        return Err(FrameError::Payload("E0 移除检测功率"));
    }
    let mut data = frame.data.clone();
    let requested = word(&data, 2);
    let (value, changed) = match data.as_slice() {
        [0, 0, _, _, 0, 0] => (current, None),
        [1, 0, _, _, 0, 0] if requested != POWER_CONTROL_FAILURE => (requested, Some(requested)),
        _ => {
            data[0] = 2;
            (POWER_CONTROL_FAILURE, None)
        }
    };
    data[2..4].copy_from_slice(&value.to_le_bytes());
    Ok((
        Frame {
            command: 0xe1,
            session: frame.session,
            data,
        },
        changed,
    ))
}

/// 读取配置和 E0 中的小端两字节字段。
fn word(bytes: &[u8], offset: usize) -> u16 {
    u16::from_le_bytes([bytes[offset], bytes[offset + 1]])
}
