//! 计算 UTC cron 的下次时刻，保留原 Go 语法、日匹配和五年搜索上界。

use anyhow::{Context, Result, bail, ensure};
use time::{Duration, OffsetDateTime, Time};

pub(super) enum Plan {
    Calendar(Calendar),
    Every(i64),
}

pub(super) struct Calendar {
    seconds: Field,
    minutes: Field,
    hours: Field,
    days: Field,
    months: Field,
    weekdays: Field,
}

struct Field {
    values: u64,
    wildcard: bool,
}

impl Field {
    fn includes(&self, value: u8) -> bool {
        self.values & (1u64 << value) != 0
    }

    fn after(&self, first: u8, last: u8) -> impl Iterator<Item = u8> {
        (first..=last).filter(|value| self.includes(*value))
    }
}

impl Calendar {
    fn next(&self, start: OffsetDateTime) -> Option<OffsetDateTime> {
        let mut day = start.date();
        let year_limit = (day.year() + 5).min(9999);
        // 秒、分、时在各自的有界范围搜索；没有合法日期时最多检查六个日历年。
        while day.year() <= year_limit {
            let dom = self.days.includes(day.day());
            let dow = self
                .weekdays
                .includes(day.weekday().number_days_from_sunday());
            let matches_day = if self.days.wildcard || self.weekdays.wildcard {
                dom && dow
            } else {
                dom || dow
            };
            if self.months.includes(day.month() as u8) && matches_day {
                let first = if day == start.date() {
                    start.time()
                } else {
                    Time::MIDNIGHT
                };
                if let Some(clock) = self.next_clock(first) {
                    return Some(day.with_time(clock).assume_utc());
                }
            }
            day = day.next_day()?;
        }
        None
    }

    fn next_clock(&self, first: Time) -> Option<Time> {
        for hour in self.hours.after(first.hour(), 23) {
            let first_minute = if hour == first.hour() {
                first.minute()
            } else {
                0
            };
            for minute in self.minutes.after(first_minute, 59) {
                let first_second = if hour == first.hour() && minute == first.minute() {
                    first.second()
                } else {
                    0
                };
                if let Some(second) = self.seconds.after(first_second, 59).next() {
                    return Time::from_hms(hour, minute, second).ok();
                }
            }
        }
        None
    }
}

impl Plan {
    pub(super) fn parse(raw: &str) -> Result<Self> {
        ensure!(
            !raw.contains("TZ=") && raw.len() <= 64,
            "时区覆盖或表达式过长"
        );
        if let Some(duration) = raw.strip_prefix("@every ") {
            return Ok(Self::Every(duration_seconds(duration)?));
        }
        let expanded = match raw {
            "@yearly" | "@annually" => "0 0 0 1 1 *",
            "@monthly" => "0 0 0 1 * *",
            "@weekly" => "0 0 0 * * 0",
            "@daily" | "@midnight" => "0 0 0 * * *",
            "@hourly" => "0 0 * * * *",
            _ => raw,
        };
        let mut fields: Vec<_> = expanded.split_whitespace().collect();
        if fields.len() == 5 {
            fields.insert(0, "0");
        }
        let [seconds, minutes, hours, days, months, weekdays] = fields.as_slice() else {
            bail!("需提供五或六个 cron 字段")
        };
        Ok(Self::Calendar(Calendar {
            seconds: parse_field(seconds, 0, 59, &[])?,
            minutes: parse_field(minutes, 0, 59, &[])?,
            hours: parse_field(hours, 0, 23, &[])?,
            days: parse_field(days, 1, 31, &[])?,
            months: parse_field(
                months,
                1,
                12,
                &[
                    "jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov",
                    "dec",
                ],
            )?,
            weekdays: parse_field(
                weekdays,
                0,
                6,
                &["sun", "mon", "tue", "wed", "thu", "fri", "sat"],
            )?,
        }))
    }

    pub(super) fn next(&self, after: OffsetDateTime) -> Option<OffsetDateTime> {
        let start = OffsetDateTime::from_unix_timestamp(after.unix_timestamp()).ok()?;
        match self {
            Self::Every(seconds) => start.checked_add(Duration::seconds(*seconds)),
            Self::Calendar(calendar) => calendar.next(start.checked_add(Duration::seconds(1))?),
        }
        .filter(|next| next.year() <= 9999)
    }
}

// 通配符配合大于一的步长时，Go 不将该字段视为通配日。
fn parse_field(field: &str, min: u8, max: u8, names: &[&str]) -> Result<Field> {
    let number = |value: &str| -> Result<u8> {
        if let Some(index) = names
            .iter()
            .position(|name| name.eq_ignore_ascii_case(value))
        {
            return Ok(min + index as u8);
        }
        value.parse::<u8>().context("cron 字段值无效")
    };
    let mut values = 0;
    let mut wildcard = false;
    for part in field.split(',').filter(|part| !part.is_empty()) {
        let (span, step) = match part.split_once('/') {
            Some((span, step)) => (span, Some(step.parse::<usize>().context("cron 步长无效")?)),
            None => (part, None),
        };
        let (low, high) = span
            .split_once('-')
            .map_or((span, None), |(a, b)| (a, Some(b)));
        let (start, end) = match (low, high) {
            ("*" | "?", _) => {
                wildcard |= step.unwrap_or(1) == 1;
                (min, max)
            }
            (start, Some(end)) => (number(start)?, number(end)?),
            (start, None) => {
                let start = number(start)?;
                (start, if step.is_some() { max } else { start })
            }
        };
        let step = step.unwrap_or(1);
        ensure!(step > 0, "cron 步长须大于零");
        ensure!(min <= start && start <= end && end <= max, "cron 字段越界");
        for value in (start..=end).step_by(step) {
            values |= 1u64 << value;
        }
    }
    ensure!(values != 0, "cron 字段为空");
    Ok(Field { values, wildcard })
}

// Go time.ParseDuration 的单位和组合顺序，@every 在整秒上调度且最小间隔一秒。
fn duration_seconds(mut raw: &str) -> Result<i64> {
    let negative = raw.starts_with('-');
    raw = raw.strip_prefix(['+', '-']).unwrap_or(raw);
    if raw == "0" {
        return Ok(1);
    }
    ensure!(!raw.is_empty(), "cron 时长为空");
    let mut nanos = 0u128;
    while !raw.is_empty() {
        let end = raw
            .find(|c: char| !c.is_ascii_digit() && c != '.')
            .context("cron 时长缺少单位")?;
        let (amount, unit) = raw.split_at(end);
        let (integer, fraction) = amount.split_once('.').unwrap_or((amount, ""));
        ensure!(
            !integer.is_empty() || !fraction.is_empty(),
            "cron 时长数字无效"
        );
        let scale = [
            ("ns", 1u128),
            ("us", 1_000),
            ("µs", 1_000),
            ("μs", 1_000),
            ("ms", 1_000_000),
            ("s", 1_000_000_000),
            ("m", 60_000_000_000),
            ("h", 3_600_000_000_000),
        ]
        .into_iter()
        .find(|(prefix, _)| unit.starts_with(prefix));
        let Some((prefix, multiplier)) = scale else {
            bail!("cron 时长单位无效")
        };
        ensure!(
            fraction.bytes().all(|b| b.is_ascii_digit()),
            "cron 时长小数无效"
        );
        let whole = if integer.is_empty() {
            0
        } else {
            integer.parse::<u128>()?
        };
        // 最细单位为纳秒，18 位小数足以在小时单位下截断到纳秒。
        let precision = fraction.len().min(18);
        let decimal = if precision == 0 {
            0
        } else {
            fraction[..precision].parse::<u128>()?
        };
        let part = whole.checked_mul(multiplier).context("cron 时长溢出")?;
        nanos = nanos
            .checked_add(part)
            .and_then(|sum| sum.checked_add(decimal * multiplier / 10u128.pow(precision as u32)))
            .context("cron 时长溢出")?;
        ensure!(
            nanos <= i64::MAX as u128 + u128::from(negative),
            "cron 时长溢出"
        );
        raw = &unit[prefix.len()..];
    }
    Ok(if negative {
        1
    } else {
        ((nanos / 1_000_000_000) as i64).max(1)
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use time::format_description::well_known::Rfc3339;

    #[test]
    fn next_runs_follow_legacy_utc_rules() {
        let parse = |value| OffsetDateTime::parse(value, &Rfc3339).unwrap();
        for (plan, after, next) in [
            ("0 * * * *", "2026-11-29T00:00:00Z", "2026-11-29T01:00:00Z"),
            (
                "0/5 * * * * *",
                "2026-11-29T00:00:01.500Z",
                "2026-11-29T00:00:05Z",
            ),
            ("@weekly", "2026-11-29T00:00:00Z", "2026-12-06T00:00:00Z"),
            (
                "0 0 15 NOV,DEC MON",
                "2026-11-29T00:00:00Z",
                "2026-11-30T00:00:00Z",
            ),
            (
                "0 0 */2 * MON",
                "2026-11-29T00:00:00Z",
                "2026-11-30T00:00:00Z",
            ),
            (
                "0 0 ?/1 * MON",
                "2026-11-30T00:00:00Z",
                "2026-12-07T00:00:00Z",
            ),
            (
                "@every 1m.5s750ms",
                "2026-11-29T00:00:00.411Z",
                "2026-11-29T00:01:01Z",
            ),
            (
                "@every -1s",
                "2026-11-29T00:00:00.411Z",
                "2026-11-29T00:00:01Z",
            ),
        ] {
            assert_eq!(
                Plan::parse(plan).unwrap().next(parse(after)),
                Some(parse(next)),
                "{plan}"
            );
        }
        for bad in [
            "TZ=UTC 0 0 * * *",
            "0 0 * * 7",
            "0 0 * * * 2029 *",
            "0 0 * * * * 2029",
            "0 0 * * MON#1",
            "0 0 1,*/0 * *",
            "@every 1d",
            "@every 99999999999h",
        ] {
            assert!(Plan::parse(bad).is_err(), "{bad}");
        }
        assert!(
            Plan::parse("0 0 31 2 *")
                .unwrap()
                .next(parse("2026-11-29T00:00:00Z"))
                .is_none()
        );
    }
}
