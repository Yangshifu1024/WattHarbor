//! 从设备累计电量生成计费分段。

use serde::Deserialize;
use time::{Duration, OffsetDateTime};

use super::{MeterSegment, meter_time};
use crate::charging::{go_zero_time, pricing::Meter};

pub(in crate::charging) const MAX_PAGE_SAMPLES: usize = 10_080;
// 与自动停机的完整扫描预算一致。最后一个读数至 END 最多再产生一个分段。
pub(in crate::charging) const MAX_SESSION_SAMPLES: usize = 80_640;
const CLOCK_SKEW: Duration = Duration::seconds(5);
const POWER_WINDOW: Duration = Duration::minutes(1);

/// 沿用 Go 的 PascalCase 设备事件 JSON，旧网关与 Rust Gateway 均提供此格式。
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(in crate::charging) struct Event {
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

#[derive(Clone, Copy, Default, Deserialize, PartialEq, Eq)]
#[serde(default, rename_all = "PascalCase")]
struct Reading {
    port: u8,
    charged_seconds: u32,
    #[serde(rename = "ChargedMWh")]
    charged_mwh: u32,
    power_deci_watts: u32,
}

impl Event {
    pub(in crate::charging) fn heartbeat_at(&self) -> Option<OffsetDateTime> {
        (self.kind == "heartbeat").then_some(self.received_at)
    }

    pub(in crate::charging) fn has_power(&self, port: u8) -> Option<bool> {
        self.charging_ports
            .as_deref()?
            .iter()
            .find(|reading| reading.port == port)
            .map(|reading| reading.power_deci_watts > 0)
    }
}

impl Reading {
    fn watts(&self) -> u32 {
        let value = self.power_deci_watts;
        value / 10 + u32::from(value % 10 >= 5)
    }
}

#[derive(Clone, Copy)]
struct Span<'a> {
    device_id: &'a str,
    port: u8,
    started_at: OffsetDateTime,
    ended_at: OffsetDateTime,
    energy_wh: u32,
    charged_seconds: u32,
}

/// 目标端口的一次心跳，保留网关接收时刻以区分设备同一累计秒内的观测。
struct TimedReading {
    received_at: OffsetDateTime,
    reading: Reading,
}

impl TimedReading {
    /// 设备累计秒数决定分段边界，同秒按网关接收先后取功率。
    fn time_key(&self) -> (u32, OffsetDateTime) {
        (self.reading.charged_seconds, self.received_at)
    }
}

/// 跨页只保存目标端口的有效读数，事件 ID 仅用于分页。
pub(super) struct Measurements<'a> {
    span: Span<'a>,
    start: OffsetDateTime,
    readings: Vec<TimedReading>,
}

impl<'a> Measurements<'a> {
    pub(super) fn for_end(start: OffsetDateTime, end: &'a Event) -> Option<Self> {
        Self::new(
            start,
            Span {
                device_id: &end.device_id,
                port: end.port,
                started_at: end.started_at,
                ended_at: end.ended_at,
                energy_wh: end.energy_wh,
                charged_seconds: end.charged_seconds,
            },
        )
    }

    fn new(start: OffsetDateTime, end: Span<'a>) -> Option<Self> {
        let elapsed = end.ended_at - start;
        if start == go_zero_time()
            || end.started_at == go_zero_time()
            || elapsed.is_negative()
            || elapsed > Duration::days(7)
            || end.ended_at - end.started_at != Duration::seconds(i64::from(end.charged_seconds))
            || (start - end.started_at).abs() > CLOCK_SKEW
        {
            return None;
        }
        Some(Self {
            span: end,
            start,
            readings: Vec::new(),
        })
    }

    pub(super) fn push(&mut self, sample: &Event) -> Option<()> {
        let end = &self.span;
        if sample.kind != "heartbeat" || sample.device_id != end.device_id {
            return Some(());
        }
        for reading in sample
            .charging_ports
            .as_deref()
            .unwrap_or_default()
            .iter()
            .filter(|r| r.port == end.port)
        {
            let at = end.started_at + Duration::seconds(i64::from(reading.charged_seconds));
            if (sample.received_at - at).abs() > CLOCK_SKEW
                || reading.charged_seconds > end.charged_seconds
                || !reading.charged_mwh.is_multiple_of(1000)
                || reading.charged_mwh / 1000 > end.energy_wh
                || self.readings.len() >= MAX_SESSION_SAMPLES
            {
                return None;
            }
            self.readings.push(TimedReading {
                received_at: sample.received_at,
                reading: *reading,
            });
        }
        Some(())
    }

    pub(super) fn finish(&mut self) -> Option<Vec<MeterSegment>> {
        self.readings.sort_unstable_by_key(TimedReading::time_key);
        let end = &self.span;
        let mut cursor = self.start;
        let mut previous = 0;
        let mut previous_power = None;
        let mut segments = Vec::with_capacity(self.readings.len());
        for group in self.readings.chunk_by(|a, b| a.time_key() == b.time_key()) {
            let reading = &group[0].reading;
            // 两个时钟均相同，只能接受相同读数的重传；冲突时无法确定实际功率顺序。
            if group[1..].iter().any(|sample| sample.reading != *reading) {
                return None;
            }
            let at = end.started_at + Duration::seconds(i64::from(reading.charged_seconds));
            let wh = reading.charged_mwh / 1000;
            let power = reading.watts();
            if at <= cursor {
                // 起充前容差内的读数和相同时间的读数必须具有相同累计电量。
                if wh != previous || cursor - at > CLOCK_SKEW {
                    return None;
                }
            } else {
                segments.push(segment(
                    cursor,
                    at,
                    wh.checked_sub(previous)?,
                    previous_power,
                    power,
                ));
                cursor = at;
                previous = wh;
            }
            previous_power = Some(power);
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
}

/// 截止于本次观测，仅采集目标端口；构段后实时估算可复用同一批已排序读数。
fn measurements_until<'a>(
    start: OffsetDateTime,
    span: Span<'a>,
    samples: &[Event],
) -> Option<Measurements<'a>> {
    if samples.len() > MAX_SESSION_SAMPLES {
        return None;
    }
    let mut meter = Measurements::new(start, span)?;
    for sample in samples.iter().filter(|s| s.received_at <= span.ended_at) {
        meter.push(sample)?;
    }
    Some(meter)
}

pub(in crate::charging) struct Observation {
    pub charged_mwh: u32,
    pub meter: Meter,
}

/// 预算判定只接受新鲜的整 Wh 心跳，并按严格结算规则生成实测分段。
pub(in crate::charging) fn budget_meter(
    start: OffsetDateTime,
    now: OffsetDateTime,
    device: &str,
    port: u8,
    samples: &[Event],
    max_age: Duration,
) -> Option<Meter> {
    let (at, reading) = samples
        .iter()
        .filter_map(|sample| {
            let at = sample.heartbeat_at()?;
            if sample.device_id != device || !(start..=now).contains(&at) || now - at > max_age {
                return None;
            }
            let reading = sample
                .charging_ports
                .as_deref()?
                .iter()
                .find(|r| r.port == port && r.charged_mwh.is_multiple_of(1000))?;
            Some((at, reading))
        })
        .max_by_key(|(at, _)| *at)?;
    let span = Span {
        device_id: device,
        port,
        started_at: at - Duration::seconds(i64::from(reading.charged_seconds)),
        ended_at: at,
        energy_wh: reading.charged_mwh / 1000,
        charged_seconds: reading.charged_seconds,
    };
    Some(Meter {
        review_required: false,
        started_at: start,
        ended_at: at,
        charged_wh: span.energy_wh,
        charged_seconds: span.charged_seconds,
        segments: measurements_until(start, span, samples)
            .and_then(|mut m| m.finish())
            .unwrap_or_default(),
    })
}

pub(in crate::charging) fn observe(
    start: OffsetDateTime,
    now: OffsetDateTime,
    device: &str,
    port: u8,
    samples: &[Event],
) -> Option<Observation> {
    let (sample, reading) = samples
        .iter()
        .filter_map(|sample| {
            if sample.kind != "heartbeat"
                || sample.device_id != device
                || !(start..=now).contains(&sample.received_at)
            {
                return None;
            }
            sample
                .charging_ports
                .as_deref()?
                .iter()
                .find(|reading| reading.port == port)
                .map(|reading| (sample, reading))
        })
        .max_by_key(|(sample, _)| sample.received_at)?;
    let span = Span {
        device_id: device,
        port,
        started_at: sample.received_at - Duration::seconds(i64::from(reading.charged_seconds)),
        ended_at: sample.received_at,
        energy_wh: reading.charged_mwh / 1000,
        charged_seconds: reading.charged_seconds,
    };
    let segments = measurements_until(start, span, samples)
        .and_then(|mut meter| {
            let mut segments = meter.finish()?;
            supplement_live_power(start, &span, &meter.readings, &mut segments);
            Some(segments)
        })
        .unwrap_or_default();
    Some(Observation {
        charged_mwh: reading.charged_mwh,
        meter: Meter {
            review_required: !reading.charged_mwh.is_multiple_of(1000),
            started_at: start,
            ended_at: span.ended_at,
            charged_wh: span.energy_wh,
            charged_seconds: span.charged_seconds,
            segments,
        },
    })
}

/// 实时估算允许补齐短时功率观测间隔，最终结算继续直接使用实测分段。
fn supplement_live_power(
    start: OffsetDateTime,
    span: &Span<'_>,
    readings: &[TimedReading],
    segments: &mut [MeterSegment],
) {
    let Some((first, rest)) = segments.split_first_mut() else {
        return;
    };
    if first.power_w.is_none()
        && first.ended_at - start <= Duration::seconds(30)
        && let Some(sample) = readings.first()
    {
        let power = sample.reading.watts();
        first.power_w = Some(power);
        first.peak_w = power;
    }
    let mut previous = first.power_w;
    for segment in rest {
        if segment.power_w.is_none()
            && segment.ended_at - segment.started_at <= Duration::seconds(180)
            && let Some(previous_watts) = previous
        {
            let start_secs = (segment.started_at - span.started_at).whole_seconds();
            let end_secs = (segment.ended_at - span.started_at).whole_seconds();
            let left =
                readings.partition_point(|r| i64::from(r.reading.charged_seconds) <= start_secs);
            let right =
                readings.partition_point(|r| i64::from(r.reading.charged_seconds) <= end_secs);
            let power = readings[..left]
                .last()
                .map_or(previous_watts, |r| r.reading.watts());
            segment.power_w = Some(power);
            segment.peak_w = readings[left..right]
                .iter()
                .fold(power, |peak, r| peak.max(r.reading.watts()));
        }
        previous = segment.power_w;
    }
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
    use crate::charging::pricing;

    fn measured(
        start: OffsetDateTime,
        end: &Event,
        samples: &[Event],
    ) -> Option<Vec<MeterSegment>> {
        let mut meter = Measurements::for_end(start, end)?;
        for sample in samples {
            meter.push(sample)?;
        }
        meter.finish()
    }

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

    // 同一设备秒的两次观测相差 700 毫秒，第二次升至高功率档，累计电量尚未变化。
    fn same_second_session() -> (Event, [Event; 4]) {
        let end = Event {
            device_id: "D-SKEW".into(),
            port: 1,
            started_at: instant(0),
            ended_at: instant(120),
            energy_wh: 4,
            charged_seconds: 120,
            ..serde_json::from_value(json!({})).unwrap()
        };
        let mut samples = [
            reading(0, 0, 1000),
            reading(60, 2000, 1000),
            reading(60, 2000, 2000),
            reading(120, 4000, 1000),
        ];
        samples[1].received_at = instant(60) + Duration::milliseconds(100);
        samples[2].received_at = instant(60) + Duration::milliseconds(800);
        samples[3].received_at = instant(120);
        (end, samples)
    }

    #[test]
    fn same_second_power_and_price_follow_receipt_time_across_insert_orders() {
        let (end, mut samples) = same_second_session();
        let mut scheme: pricing::Scheme = serde_json::from_value(json!({
            "name":"实时功率", "amount":{"algorithm":"server_realtime_power","periods":[{
                "end_minute":1440, "tiers":[{"max_watts":100,"electric_cents":60},
                {"max_watts":9990,"electric_cents":180}]}]},
            "packages":[{"id":1,"name":"预付","mode":"amount","price_cents":100}]
        }))
        .unwrap();
        scheme.normalize();
        scheme.validate_input().unwrap();
        let offer = scheme.offers(1, 1, &end.device_id).unwrap().remove(0);
        for _ in 0..2 {
            let segments = measured(end.started_at, &end, &samples).unwrap();
            assert_eq!(
                segments
                    .iter()
                    .map(|s| (s.started_at, s.ended_at, s.energy_wh, s.power_w, s.peak_w))
                    .collect::<Vec<_>>(),
                [
                    (instant(0), instant(60), 2, Some(100), 100),
                    (instant(60), instant(120), 2, Some(200), 200)
                ]
            );
            let meter = Meter {
                review_required: false,
                started_at: end.started_at,
                ended_at: end.ended_at,
                charged_wh: end.energy_wh,
                charged_seconds: end.charged_seconds,
                segments,
            };
            // 各一分钟按每小时 60 分和 180 分分别计 1 分和 3 分。
            assert_eq!(
                pricing::price(&scheme, &offer, &meter).unwrap(),
                pricing::Fee::split(4, 0).unwrap()
            );
            let budget = budget_meter(
                end.started_at,
                end.ended_at,
                &end.device_id,
                1,
                &samples,
                Duration::seconds(30),
            )
            .unwrap();
            assert!(budget == meter);
            let live = observe(end.started_at, end.ended_at, &end.device_id, 1, &samples).unwrap();
            assert!(live.meter == meter);
            samples.swap(1, 2);
        }
    }

    #[test]
    fn conflicting_power_at_identical_receipt_time_has_no_measured_segments() {
        let (end, mut samples) = same_second_session();
        samples[2].received_at = samples[1].received_at;
        for _ in 0..2 {
            assert!(measured(end.started_at, &end, &samples).is_none());
            let live = observe(end.started_at, end.ended_at, &end.device_id, 1, &samples).unwrap();
            assert!(live.meter.segments.is_empty());
            samples.swap(1, 2);
        }
        // 同时同值的重传保留原分段。
        samples[2] = reading(60, 2000, 1000);
        samples[2].received_at = samples[1].received_at;
        assert_eq!(measured(end.started_at, &end, &samples).unwrap().len(), 2);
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
    fn live_power_uses_late_inserted_earlier_readings() {
        let samples = [reading(100, 2000, 2000), reading(20, 1000, 1000)];
        let view = observe(instant(1), instant(101), "D-SKEW", 1, &samples).unwrap();
        let segments = view.meter.segments;
        assert_eq!(segments.len(), 2);
        assert_eq!((segments[0].power_w, segments[0].peak_w), (Some(100), 100));
        assert_eq!((segments[1].power_w, segments[1].peak_w), (Some(100), 200));
    }

    #[test]
    fn budget_selects_freshest_target_across_late_inserts() {
        let mut other = reading(10, 1000, 0);
        other.charging_ports.as_mut().unwrap().remove(0);
        let samples = [
            reading(0, 0, 1000),
            reading(60, 3000, 2000),
            reading(40, 2000, 1500),
            other,
            reading(90, 4000, 1000),
        ];
        let meter = budget_meter(
            instant(1),
            instant(63),
            "D-SKEW",
            1,
            &samples,
            Duration::seconds(30),
        )
        .unwrap();
        assert_eq!(
            (meter.ended_at, meter.charged_wh, meter.charged_seconds),
            (instant(61), 3, 60)
        );
        assert_eq!(
            meter
                .segments
                .iter()
                .map(|s| (s.energy_wh, s.power_w))
                .collect::<Vec<_>>(),
            [(2, Some(100)), (1, Some(150))]
        );
        assert!(
            budget_meter(
                instant(1),
                instant(130),
                "D-SKEW",
                1,
                &samples,
                Duration::seconds(30)
            )
            .is_none()
        );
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
            vec![reading(40, 1000, 1500), reading(20, 2000, 1500)],
            vec![reading(20, 1000, 1500), reading(20, 2000, 1500)],
            vec![reading(20, 2001, 1500)],
            vec![reading(20, 5000, 1500)],
            vec![reading(60, 3000, 1500)],
        ] {
            assert!(measured(instant(1), &end, &samples).is_none());
        }
    }
}
