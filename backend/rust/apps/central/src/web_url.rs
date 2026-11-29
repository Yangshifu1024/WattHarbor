//! 人工登记的外部 HTTPS 链接校验。

use reqwest::Url;

pub(crate) fn valid_https_url(value: &str) -> bool {
    if value.len() > 512 || value.trim() != value || value.chars().any(char::is_control) {
        return false;
    }
    let Some(authority) = value
        .split_once("://")
        .filter(|(scheme, _)| scheme.eq_ignore_ascii_case("https"))
        .and_then(|(_, tail)| tail.split(['/', '?', '#']).next())
    else {
        return false;
    };
    !authority.is_empty()
        && !authority.contains(['@', '\\'])
        && Url::parse(value).is_ok_and(|url| url.host().is_some())
}
