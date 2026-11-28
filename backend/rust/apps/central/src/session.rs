//! 用户和后台会话共享刷新机制，各自使用独立 Redis 命名空间。

use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use redis::{AsyncCommands, Script, aio::ConnectionManager};
use serde::{
    Deserialize, Deserializer, Serialize, Serializer,
    de::{DeserializeOwned, Error as _},
};
use sha2::{Digest, Sha256};

const TTL_SECONDS: u64 = 7 * 24 * 60 * 60;
const ROTATE: &str = include_str!("rotate_session.lua");
const REVOKE: &str = include_str!("revoke_session.lua");

#[derive(Debug, thiserror::Error)]
pub enum Error {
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

/// Redis Lua 要以字符串读写整数，以免旧数字在回写时按双精度舍入。
#[derive(Clone, Copy, Default, PartialEq)]
pub struct ExactId(pub u64);

impl Serialize for ExactId {
    fn serialize<S: Serializer>(&self, serial: S) -> Result<S::Ok, S::Error> {
        serial.serialize_str(&self.0.to_string())
    }
}

impl<'de> Deserialize<'de> for ExactId {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        #[derive(Deserialize)]
        #[serde(untagged)]
        enum Id {
            Decimal(String),
            Legacy(u64),
        }
        let id = match Id::deserialize(deserializer)? {
            Id::Legacy(id) => id,
            Id::Decimal(text) if text.bytes().all(|byte| byte.is_ascii_digit()) => {
                text.parse().map_err(|_| D::Error::custom("会话整数无效"))?
            }
            Id::Decimal(_) => return Err(D::Error::custom("会话整数无效")),
        };
        Ok(Self(id))
    }
}

#[derive(Serialize)]
struct Stored<'a, T> {
    #[serde(flatten)]
    record: &'a T,
    digest: String,
}

pub struct Rotated<T> {
    pub record: T,
    pub sid: String,
    pub refresh: String,
}

pub struct Layout {
    pub key_prefix: &'static str,
    pub token_prefix: &'static str,
    pub exact_fields: &'static [&'static str],
}

impl Layout {
    fn key(&self, sid: &str) -> String {
        format!("{}{sid}", self.key_prefix)
    }

    pub async fn create<T: Serialize>(
        &self,
        cache: &ConnectionManager,
        identity: &T,
    ) -> Result<(String, String), Error> {
        let sid = random::<16>()?;
        let secret = random::<32>()?;
        let record = serde_json::to_string(&Stored {
            record: identity,
            digest: digest(&secret),
        })?;
        let _: () = cache
            .clone()
            .set_ex(self.key(&sid), record, TTL_SECONDS)
            .await?;
        Ok((sid.clone(), format!("{}{sid}.{secret}", self.token_prefix)))
    }

    pub async fn rotate<T: DeserializeOwned>(
        &self,
        cache: &ConnectionManager,
        token: &str,
    ) -> Result<Rotated<T>, Error> {
        let (sid, old_secret) = self.parse(token)?;
        let secret = random::<32>()?;
        let value: Option<String> = Script::new(ROTATE)
            .key(self.key(sid))
            .arg(digest(old_secret))
            .arg(digest(&secret))
            .arg(self.exact_fields)
            .invoke_async(&mut cache.clone())
            .await?;
        let record = serde_json::from_str(&value.ok_or(Error::Invalid)?)?;
        Ok(Rotated {
            record,
            sid: sid.to_owned(),
            refresh: format!("{}{sid}.{secret}", self.token_prefix),
        })
    }

    pub async fn revoke(&self, cache: &ConnectionManager, token: &str) -> Result<(), Error> {
        let (sid, secret) = self.parse(token)?;
        let revoked: u64 = Script::new(REVOKE)
            .key(self.key(sid))
            .arg(digest(secret))
            .invoke_async(&mut cache.clone())
            .await?;
        if revoked == 1 {
            Ok(())
        } else {
            Err(Error::Invalid)
        }
    }

    pub async fn exists(&self, cache: &ConnectionManager, sid: &str) -> Result<bool, Error> {
        Ok(cache.clone().exists(self.key(sid)).await?)
    }

    pub async fn read<T: DeserializeOwned>(
        &self,
        cache: &ConnectionManager,
        sid: &str,
    ) -> Result<Option<T>, Error> {
        let record: Option<String> = cache.clone().get(self.key(sid)).await?;
        Ok(record.as_deref().map(serde_json::from_str).transpose()?)
    }

    pub async fn remove(&self, cache: &ConnectionManager, sid: &str) -> Result<(), Error> {
        Ok(cache.clone().del(self.key(sid)).await?)
    }

    fn parse<'a>(&self, token: &'a str) -> Result<(&'a str, &'a str), Error> {
        let (sid, secret) = token
            .strip_prefix(self.token_prefix)
            .and_then(|value| value.split_once('.'))
            .ok_or(Error::Invalid)?;
        // Go 无填充解码保留非零尾位兼容性，摘要仍按原始令牌字符计算。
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
}

pub fn random<const N: usize>() -> Result<String, Error> {
    let mut bytes = [0; N];
    getrandom::fill(&mut bytes).map_err(|_| Error::Random)?;
    Ok(URL_SAFE_NO_PAD.encode(bytes))
}

fn digest(secret: &str) -> String {
    hex::encode(Sha256::digest(secret.as_bytes()))
}
