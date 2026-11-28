//! 从设备累计电量生成计费分段。

use serde::Deserialize;
use time::{Duration, OffsetDateTime};

use super::{MeterSegment, meter_time};
use crate::charging::go_zero_time;

pub(super) const MAX_SAMPLES: usize = 10080;
const CLOCK_SKEW: Duration = Duration::seconds(5);
const POWER_WINDOW: Duration = Duration::minutes(1);

/// 沿用 Go 的 PascalCase 设备事件 JSON，旧网关与 Rust Gateway 均提供此格式。
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Event {
    #[serde(default, rename = "DeviceID")]
    pub device_id: String,
    #[serde(default)]
    pub port: u8,
    #[serde(default)]
    pub order_number: String,
    #[serde(default, rename = "EnergyMilliKWh")]
    pub energy_wh: u32,
    #[serde(default)]
    pub charged_seconds: u32,
    #[serde(default)]
    pub stop_reason: u8,
    #[serde(default)]
    pub consumer_type: u8,
    #[serde(default = "go_zero_time", deserialize_with = "meter_time")]
    pub started_at: OffsetDateTime,
    #[serde(default = "go_zero_time", deserialize_with = "meter_time")]
    pub ended_at: OffsetDateTime,
    #[serde(default = "go_zero_time", deserialize_with = "meter_time")]
    pub received_at: OffsetDateTime,
    #[serde(default, rename = "Type")]
    kind: String,
    #[serde(default)]
    charging_ports: Option<Vec<Reading>>,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Reading {
    port: u8,
    charged_seconds: u32,
    #[serde(rename = "ChargedMWh")]
    charged_mwh: u32,
    power_deci_watts: u32,
}

/// 只使用相邻累计读数的差额。时钟、读数顺序、总量不符时保留空分段供复核。
pub(super) fn measured(
    start: OffsetDateTime,
    end: &Event,
    samples: &[Event],
) -> Option<Vec<MeterSegment>> {
    let elapsed = end.ended_at - start;
    if start == go_zero_time()
        || end.started_at == go_zero_time()
        || elapsed.is_negative()
        || elapsed > Duration::days(7)
        || end.ended_at - end.started_at != Duration::seconds(i64::from(end.charged_seconds))
        || (start - end.started_at).abs() > CLOCK_SKEW
        || samples.len() > MAX_SAMPLES
    {
        return None;
    }
    let mut cursor = start;
    let mut previous = 0;
    let mut previous_power = None;
    let mut segments = Vec::new();
    for sample in samples
        .iter()
        .filter(|s| s.kind == "heartbeat" && s.device_id == end.device_id)
    {
        for reading in sample
            .charging_ports
            .as_deref()
            .unwrap_or_default()
            .iter()
            .filter(|r| r.port == end.port)
        {
            let at = end.started_at + Duration::seconds(i64::from(reading.charged_seconds));
            let wh = reading.charged_mwh / 1000;
            if (sample.received_at - at).abs() > CLOCK_SKEW
                || reading.charged_seconds > end.charged_seconds
                || !reading.charged_mwh.is_multiple_of(1000)
                || wh < previous
                || wh > end.energy_wh
            {
                return None;
            }
            let watts = reading.power_deci_watts;
            let power = watts / 10 + u32::from(watts % 10 >= 5);
            if at <= cursor {
                // 起充前容差内的读数和相同时间的读数仅在累计电量未变化时有效。
                if wh != previous || (at < cursor && (at >= start || start - at > CLOCK_SKEW)) {
                    return None;
                }
            } else {
                segments.push(segment(cursor, at, wh - previous, previous_power, power));
                cursor = at;
                previous = wh;
            }
            previous_power = Some(power);
        }
    }
    if segments.is_empty() {
        return None;
    }
    if cursor == end.ended_at {
        if previous != end.energy_wh {
            return None;
        }
    } else {
        segments.push(segment(
            cursor,
            end.ended_at,
            end.energy_wh - previous,
            previous_power,
            previous_power.unwrap_or_default(),
        ));
    }
    Some(segments)
}

fn segment(
    start: OffsetDateTime,
    end: OffsetDateTime,
    energy_wh: u32,
    previous_power: Option<u32>,
    power: u32,
) -> MeterSegment {
    let power_w = previous_power.filter(|_| end - start <= POWER_WINDOW);
    MeterSegment {
        started_at: start,
        ended_at: end,
        energy_wh,
        peak_w: power_w.map_or(0, |previous| previous.max(power)),
        power_w,
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    fn instant(seconds: u32) -> OffsetDateTime {
        OffsetDateTime::from_unix_timestamp(1_791_187_794 + i64::from(seconds)).unwrap()
    }

    fn reading(seconds: u32, energy_mwh: u32, watts: u32) -> Event {
        serde_json::from_value(json!({
            "Type": "heartbeat",
            "DeviceID": "D-SKEW",
            "ReceivedAt": instant(seconds + 1).format(&time::format_description::well_known::Rfc3339).unwrap(),
            "ChargingPorts": [
                {"Port": 1, "ChargedSeconds": seconds, "ChargedMWh": energy_mwh, "PowerDeciWatts": watts},
                {"Port": 2, "ChargedSeconds": 0, "ChargedMWh": 12345}
            ]
        })).unwrap()
    }

    #[test]
    fn preserves_boundary_energy_and_explicit_zero_power() {
        let mut end = Event {
            device_id: "D-SKEW".into(),
            port: 1,
            started_at: instant(0),
            ended_at: instant(80),
            energy_wh: 4,
            charged_seconds: 80,
            ..serde_json::from_value(json!({})).unwrap()
        };
        let samples = [reading(0, 0, 0), reading(20, 2000, 1495)];
        let result = measured(instant(1), &end, &samples).unwrap();
        assert_eq!(result.len(), 2);
        assert_eq!(result[0].started_at, instant(1));
        assert_eq!(result[0].ended_at, instant(20));
        assert_eq!(result[0].power_w, Some(0));
        assert_eq!(result[0].peak_w, 150);
        assert_eq!(result[0].energy_wh, 2);
        assert_eq!(result[1].energy_wh, 2);
        assert_eq!(result[1].power_w, Some(150));

        end.ended_at = instant(81);
        end.charged_seconds = 81;
        let result = measured(instant(1), &end, &samples).unwrap();
        assert_eq!(result[1].power_w, None);
        assert_eq!(result[1].energy_wh, 2);
    }

    #[test]
    fn inconsistent_readings_never_generate_partial_evidence() {
        let end = Event {
            device_id: "D-SKEW".into(),
            port: 1,
            started_at: instant(0),
            ended_at: instant(60),
            energy_wh: 4,
            charged_seconds: 60,
            ..serde_json::from_value(json!({})).unwrap()
        };
        for samples in [
            vec![reading(0, 1000, 1500), reading(20, 2000, 1500)],
            vec![reading(40, 2000, 1500), reading(20, 2000, 1500)],
            vec![reading(20, 2001, 1500)],
            vec![reading(20, 5000, 1500)],
            vec![reading(60, 3000, 1500)],
        ] {
            assert!(measured(instant(1), &end, &samples).is_none());
        }
    }
}
