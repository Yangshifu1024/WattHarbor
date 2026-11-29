use protocol_dc589::Parameters;

use super::{cards::Cards, health::Sensors};

/// 主板参数及 E0 可调的移除检测功率。
#[derive(Clone, Copy, Default)]
pub(super) struct Settings {
    /// 已通过固件校验的原始五档字节。
    pub(super) parameters: Parameters,
    /// E0 移除检测阈值，单位 0.1 W。
    pub(super) remove_power_deciwatts: u16,
}

impl Settings {
    /// 更新运行期依赖的两个值。参数表是温度阈值及 B6 本地金额的来源。
    pub(super) fn apply(&self, sensors: &mut Sensors, cards: &mut Cards) {
        let table = self.parameters.table();
        sensors.temperature_guard = table.temperature_guard;
        cards.debit_tenths = (table.card_amount_cents / 10) as u8;
    }
}
