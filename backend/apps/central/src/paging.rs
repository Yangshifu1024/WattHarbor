//! 用户与后台的分页限制，重复查询参数沿用首值。

use std::borrow::Cow;

pub(super) struct Page {
    pub number: u32,
    pub size: u32,
}

impl Page {
    pub(super) fn offset(&self) -> u32 {
        (self.number - 1) * self.size
    }
}

pub(super) fn query<'a>(raw: &'a str, field: &str) -> Option<Cow<'a, str>> {
    form_urlencoded::parse(raw.as_bytes())
        .find(|(key, _)| key == field)
        .map(|(_, value)| value)
}

pub(super) fn read(raw: &str, default_size: u32) -> Result<Page, &'static str> {
    read_limit(raw, default_size, 100_000)
}

pub(super) fn read_limit(
    raw: &str,
    default_size: u32,
    max_page: u32,
) -> Result<Page, &'static str> {
    let number = parse(raw, "page", 1, max_page).ok_or("分页参数无效")?;
    let size =
        parse(raw, "page_size", default_size, 100).ok_or("分页参数无效：page_size 为 1–100")?;
    Ok(Page { number, size })
}

fn parse(raw: &str, field: &str, default: u32, max: u32) -> Option<u32> {
    match query(raw, field).filter(|value| !value.is_empty()) {
        Some(value) => value.parse().ok().filter(|value| (1..=max).contains(value)),
        None => Some(default),
    }
}

/// 转义 MySQL LIKE 中的通配符，查询语句使用 ESCAPE '!'。
pub(super) fn like_pattern(keyword: &str) -> String {
    format!(
        "%{}%",
        keyword
            .replace('!', "!!")
            .replace('%', "!%")
            .replace('_', "!_")
    )
}
