//! Redis 用户会话沿用七天绝对期限和一次性刷新令牌。

use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use redis::{AsyncCommands, Script, aio::ConnectionManager};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

const TTL_SECONDS: u64 = 7 * 24 * 60 * 60;
const KEY_PREFIX: &str = "user:session:";
const TOKEN_PREFIX: &str = "RT_";
const ROTATE: &str = include_str!("rotate_session.lua");
const REVOKE: &str = include_str!("revoke_session.lua");

#[derive(Debug, thiserror::Error)]
pub(super) enum Error {
    #[error("刷新令牌无效")]
    Invalid,
    #[error("会话 Redis 操作失败")]
    Redis(#[from] redis::RedisError),
    #[error("会话记录无效")]
    Json(#[from] serde_json::Error),
    #[error("会话记录的用户号码无效")]
    UserId,
    #[error("读取安全随机源失败")]
    Random,
}

#[derive(Serialize)]
struct NewSession<'a> {
    uid: String,
    openid: &'a str,
    digest: String,
}

#[derive(Deserialize)]
struct ExistingSession {
    uid: StoredUserId,
    openid: String,
}

#[derive(Deserialize)]
#[serde(untagged)]
enum StoredUserId {
    Decimal(String),
    Legacy(u64),
}

impl StoredUserId {
    fn get(self) -> Result<u64, Error> {
        let id = match self {
            Self::Legacy(id) => id,
            Self::Decimal(text) => {
                if !text.bytes().all(|byte| byte.is_ascii_digit()) {
                    return Err(Error::UserId);
                }
                text.parse().map_err(|_| Error::UserId)?
            }
        };
        if id == 0 { Err(Error::UserId) } else { Ok(id) }
    }
}

pub(super) struct Rotated {
    pub user_id: u64,
    pub openid: String,
    pub sid: String,
    pub refresh: String,
}

pub(super) async fn create(
    cache: &ConnectionManager,
    id: u64,
    openid: &str,
) -> Result<(String, String), Error> {
    let sid = random::<16>()?;
    let secret = random::<32>()?;
    let record = serde_json::to_string(&NewSession {
        uid: id.to_string(),
        openid,
        digest: digest(&secret),
    })?;
    let mut cache = cache.clone();
    let _: () = cache
        .set_ex(format!("{KEY_PREFIX}{sid}"), record, TTL_SECONDS)
        .await?;
    let refresh = format!("{TOKEN_PREFIX}{sid}.{secret}");
    Ok((sid, refresh))
}

pub(super) async fn rotate(cache: &ConnectionManager, token: &str) -> Result<Rotated, Error> {
    let (sid, old_secret) = parse(token)?;
    let secret = random::<32>()?;
    let value: Option<String> = Script::new(ROTATE)
        .key(format!("{KEY_PREFIX}{sid}"))
        .arg(digest(old_secret))
        .arg(digest(&secret))
        .arg("uid")
        .invoke_async(&mut cache.clone())
        .await?;
    let record: ExistingSession = serde_json::from_str(&value.ok_or(Error::Invalid)?)?;
    Ok(Rotated {
        user_id: record.uid.get()?,
        openid: record.openid,
        sid: sid.to_owned(),
        refresh: format!("{TOKEN_PREFIX}{sid}.{secret}"),
    })
}

pub(super) async fn revoke(cache: &ConnectionManager, token: &str) -> Result<(), Error> {
    let (sid, secret) = parse(token)?;
    let revoked: u64 = Script::new(REVOKE)
        .key(format!("{KEY_PREFIX}{sid}"))
        .arg(digest(secret))
        .invoke_async(&mut cache.clone())
        .await?;
    if revoked == 1 {
        Ok(())
    } else {
        Err(Error::Invalid)
    }
}

pub(super) async fn exists(cache: &ConnectionManager, sid: &str) -> Result<bool, Error> {
    Ok(cache.clone().exists(format!("{KEY_PREFIX}{sid}")).await?)
}

fn random<const N: usize>() -> Result<String, Error> {
    let mut bytes = [0; N];
    getrandom::fill(&mut bytes).map_err(|_| Error::Random)?;
    Ok(URL_SAFE_NO_PAD.encode(bytes))
}

fn digest(secret: &str) -> String {
    hex::encode(Sha256::digest(secret.as_bytes()))
}

fn parse(token: &str) -> Result<(&str, &str), Error> {
    let (sid, secret) = token
        .strip_prefix(TOKEN_PREFIX)
        .and_then(|value| value.split_once('.'))
        .ok_or(Error::Invalid)?;
    // Go 的无填充解码保留非零尾位兼容性，摘要仍按原始令牌字符计算。
    let decoder = base64::engine::GeneralPurpose::new(
        &base64::alphabet::URL_SAFE,
        base64::engine::general_purpose::NO_PAD.with_decode_allow_trailing_bits(true),
    );
    if sid.len() != 22
        || secret.len() != 43
        || decoder.decode(sid).is_err()
        || decoder.decode(secret).is_err()
    {
        return Err(Error::Invalid);
    }
    Ok((sid, secret))
}
