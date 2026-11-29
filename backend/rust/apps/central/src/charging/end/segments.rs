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

#[derive(Default, Deserialize)]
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

/// 分页之间保留上条读数，累计电量及功率只由相邻实测值产生。
pub(super) struct Measurements<'a> {
    span: Span<'a>,
    start: OffsetDateTime,
    cursor: OffsetDateTime,
    previous: u32,
    previous_power: Option<u32>,
    segments: Vec<MeterSegment>,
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
            cursor: start,
            previous: 0,
            previous_power: None,
            segments: Vec::new(),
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
            let wh = reading.charged_mwh / 1000;
            if (sample.received_at - at).abs() > CLOCK_SKEW
                || reading.charged_seconds > end.charged_seconds
                || !reading.charged_mwh.is_multiple_of(1000)
                || wh < self.previous
                || wh > end.energy_wh
            {
                return None;
            }
            let power = reading.watts();
            if at <= self.cursor {
                // 起充前容差内的读数和相同时间的读数仅在累计电量未变化时有效。
                if wh != self.previous
                    || (at < self.cursor && (at >= self.start || self.start - at > CLOCK_SKEW))
                {
                    return None;
                }
            } else {
                self.segments.push(segment(
                    self.cursor,
                    at,
                    wh - self.previous,
                    self.previous_power,
                    power,
                ));
                self.cursor = at;
                self.previous = wh;
            }
            self.previous_power = Some(power);
        }
        Some(())
    }

    pub(super) fn finish(mut self) -> Option<Vec<MeterSegment>> {
        let end = &self.span;
        if self.segments.is_empty() {
            return None;
        }
        if self.cursor == end.ended_at {
            if self.previous != end.energy_wh {
                return None;
            }
        } else {
            self.segments.push(segment(
                self.cursor,
                end.ended_at,
                end.energy_wh - self.previous,
                self.previous_power,
                self.previous_power.unwrap_or_default(),
            ));
        }
        Some(self.segments)
    }
}

fn measured_span(
    start: OffsetDateTime,
    span: &Span<'_>,
    samples: &[Event],
) -> Option<Vec<MeterSegment>> {
    if samples.len() > MAX_SESSION_SAMPLES {
        return None;
    }
    let mut meter = Measurements::new(start, *span)?;
    for sample in samples {
        meter.push(sample)?;
    }
    meter.finish()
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
    for sample in samples.iter().rev() {
        let at = sample.received_at;
        if at > now || at < start || now - at > max_age {
            break;
        }
        if sample.kind != "heartbeat" || sample.device_id != device {
            continue;
        }
        let reading = sample
            .charging_ports
            .as_deref()
            .unwrap_or_default()
            .iter()
            .find(|reading| reading.port == port && reading.charged_mwh.is_multiple_of(1000));
        let Some(reading) = reading else { continue };
        let span = Span {
            device_id: device,
            port,
            started_at: at - Duration::seconds(i64::from(reading.charged_seconds)),
            ended_at: at,
            energy_wh: reading.charged_mwh / 1000,
            charged_seconds: reading.charged_seconds,
        };
        return Some(Meter {
            review_required: false,
            started_at: start,
            ended_at: at,
            charged_wh: span.energy_wh,
            charged_seconds: span.charged_seconds,
            segments: measured_span(start, &span, samples).unwrap_or_default(),
        });
    }
    None
}

pub(in crate::charging) fn observe(
    start: OffsetDateTime,
    now: OffsetDateTime,
    device: &str,
    port: u8,
    samples: &[Event],
) -> Option<Observation> {
    let (index, sample, reading) =
        samples
            .iter()
            .enumerate()
            .rev()
            .find_map(|(index, sample)| {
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
                    .map(|reading| (index, sample, reading))
            })?;
    let span = Span {
        device_id: device,
        port,
        started_at: sample.received_at - Duration::seconds(i64::from(reading.charged_seconds)),
        ended_at: sample.received_at,
        energy_wh: reading.charged_mwh / 1000,
        charged_seconds: reading.charged_seconds,
    };
    let inputs = &samples[..=index];
    let mut segments = measured_span(start, &span, inputs).unwrap_or_default();
    supplement_live_power(start, &span, inputs, &mut segments);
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
    samples: &[Event],
    segments: &mut [MeterSegment],
) {
    let readings = || {
        samples
            .iter()
            .filter(|sample| sample.device_id == span.device_id)
            .flat_map(|sample| sample.charging_ports.as_deref().unwrap_or_default())
            .filter(|reading| reading.port == span.port)
    };
    let Some((first, rest)) = segments.split_first_mut() else {
        return;
    };
    if first.power_w.is_none()
        && first.ended_at - start <= Duration::seconds(30)
        && let Some(reading) = readings().next()
    {
        let power = reading.watts();
        first.power_w = Some(power);
        first.peak_w = power;
    }
    let mut previous = first.power_w;
    for segment in rest {
        if segment.power_w.is_none()
            && segment.ended_at - segment.started_at <= Duration::seconds(180)
            && let Some(mut power) = previous
        {
            let mut peak = 0;
            for reading in readings() {
                let at = span.started_at + Duration::seconds(i64::from(reading.charged_seconds));
                if at <= segment.started_at {
                    power = reading.watts();
                } else if at <= segment.ended_at {
                    peak = peak.max(reading.watts());
                }
            }
            segment.power_w = Some(power);
            segment.peak_w = peak.max(power);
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
