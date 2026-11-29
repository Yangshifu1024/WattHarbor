//! 仅缓存成功提交的最近充电采样，供最新曲线读库失败时使用。

use std::{collections::HashMap, sync::Mutex};

use time::{Duration, OffsetDateTime};

const RETENTION: Duration = Duration::minutes(2);
const SWEEP_PERIOD: Duration = Duration::minutes(1);
const MAX_PORTS: usize = 8192;

/// 用于最新曲线回退读取的已提交样本。功率单位 0.1 W，电量单位 mWh。
#[derive(Clone)]
pub struct Snapshot {
    pub board: String,
    pub port: u8,
    pub order_id: u64,
    pub order_no: String,
    pub at: OffsetDateTime,
    pub power_deciwatts: u32,
    pub charged_mwh: u32,
    pub voltage_v: u16,
    pub temperature_c: i16,
}

/// 每端口保留最新的一条记录，读写锁的范围限于内存检索和更新。
#[derive(Default)]
pub struct LatestSamples(Mutex<Cache>);

#[derive(Default)]
struct Cache {
    records: HashMap<(String, u8), Snapshot>,
    last_sweep: Option<OffsetDateTime>,
}

impl LatestSamples {
    /// 必须在写采样事务提交后调用。旧样本不会覆盖更新的读数。
    pub fn record(&self, samples: Vec<Snapshot>, now: OffsetDateTime) {
        if samples.is_empty() {
            return;
        }
        let mut cache = self.0.lock().expect("采样缓存锁未中毒");
        let cutoff = now - RETENTION;
        if cache
            .last_sweep
            .is_none_or(|last| now - last >= SWEEP_PERIOD)
        {
            cache.records.retain(|_, sample| sample.at >= cutoff);
            cache.last_sweep = Some(now);
        }
        for sample in samples {
            let key = (sample.board.clone(), sample.port);
            if sample.at < cutoff
                || cache
                    .records
                    .get(&key)
                    .map_or(cache.records.len() >= MAX_PORTS, |current| {
                        sample.at < current.at
                    })
            {
                continue;
            }
            cache.records.insert(key, sample);
        }
    }

    /// 仅返回当前端口未过期的快照，接口仍需校验订单和时间窗。
    pub fn find(&self, board: &str, port: u8, now: OffsetDateTime) -> Option<Snapshot> {
        self.0
            .lock()
            .expect("采样缓存锁未中毒")
            .records
            .get(&(board.to_owned(), port))
            .filter(|sample| now - sample.at <= RETENTION)
            .cloned()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn latest_uses_recent_samples_and_ignores_late_receipts() {
        let cache = LatestSamples::default();
        let now = OffsetDateTime::from_unix_timestamp(1_750_000_000).unwrap();
        let sample = Snapshot {
            board: "board".to_owned(),
            port: 1,
            order_id: 2,
            order_no: "current-order".to_owned(),
            at: now,
            power_deciwatts: 2090,
            charged_mwh: 2_000,
            voltage_v: 230,
            temperature_c: -5,
        };
        let late = Snapshot {
            order_id: 1,
            at: now - Duration::seconds(1),
            ..sample.clone()
        };
        cache.record(vec![sample, late], now);
        assert_eq!(cache.find("board", 1, now).unwrap().order_id, 2);
        assert!(cache.find("board", 2, now).is_none());
        assert!(cache.find("board", 1, now + RETENTION).is_some());
        assert!(
            cache
                .find("board", 1, now + RETENTION + Duration::seconds(1))
                .is_none()
        );
    }
}
