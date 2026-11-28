use std::collections::BTreeMap;

use protocol_dc589::CardStatusReply;
use serde::{Deserialize, Serialize};

/// 设备本地刷卡配置及最近一条平台卡状态。
#[derive(Clone, Deserialize, Serialize)]
#[serde(default)]
pub(super) struct Cards {
    /// 本地 B6 申报金额，单位 0.1 元。
    pub(super) debit_tenths: u8,
    /// 用卡号索引的 BD/D1 显示缓存。
    pub(super) statuses: BTreeMap<u32, CardStatus>,
}

impl Default for Cards {
    fn default() -> Self {
        Self {
            debit_tenths: 10,
            statuses: BTreeMap::new(),
        }
    }
}

/// 与 Go 模拟器本地状态接口一致的平台卡状态。
#[derive(Clone, Deserialize, Serialize)]
pub(super) struct CardStatus {
    /// 平台报告卡是否有效。
    pub(super) valid: bool,
    /// 卡余额，单位 0.1 元。
    pub(super) balance_tenths: u16,
    /// 最近状态是否源于 BD 刷卡拒绝。
    pub(super) denied: bool,
}

impl Cards {
    /// 用最新平台应答更新卡的显示数据。
    pub(super) fn record(&mut self, reply: CardStatusReply) {
        self.statuses.insert(
            reply.card,
            CardStatus {
                valid: reply.valid,
                balance_tenths: reply.balance_tenths,
                denied: reply.denied,
            },
        );
    }
}
