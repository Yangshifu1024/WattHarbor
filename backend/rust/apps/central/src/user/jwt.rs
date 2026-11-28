//! 用户 HS256 访问令牌，沿用 Go 的字段和有效期。

use anyhow::{Result, ensure};
use jsonwebtoken::{Algorithm, DecodingKey, EncodingKey, Header, Validation, decode, encode};
use serde::{Deserialize, Serialize};
use time::OffsetDateTime;

pub const ACCESS_SECONDS: i64 = 900;

pub struct Jwt {
    signing: EncodingKey,
    verifying: DecodingKey,
    validation: Validation,
}

#[derive(Clone, Serialize, Deserialize)]
struct Claims {
    sub: String,
    kind: String,
    openid: String,
    sid: String,
    iat: i64,
    exp: i64,
}

impl Jwt {
    pub fn new(secret: &str) -> Result<Self> {
        ensure!(secret.len() >= 32, "JWT_SECRET 至少需要 32 字节");
        let mut validation = Validation::new(Algorithm::HS256);
        validation.leeway = 0;
        validation.validate_aud = false;
        validation.validate_nbf = true;
        Ok(Self {
            signing: EncodingKey::from_secret(secret.as_bytes()),
            verifying: DecodingKey::from_secret(secret.as_bytes()),
            validation,
        })
    }

    /// 签发用户令牌，用户号以十进制字符串无损传输。
    pub(super) fn sign(
        &self,
        id: u64,
        openid: &str,
        sid: &str,
    ) -> jsonwebtoken::errors::Result<String> {
        let iat = OffsetDateTime::now_utc().unix_timestamp();
        encode(
            &Header::new(Algorithm::HS256),
            &Claims {
                sub: id.to_string(),
                kind: "user".to_owned(),
                openid: openid.to_owned(),
                sid: sid.to_owned(),
                iat,
                exp: iat + ACCESS_SECONDS,
            },
            &self.signing,
        )
    }

    /// 校验签名、有效期和令牌来源。会话及账号状态另由业务实时确认。
    pub(super) fn verify(&self, token: &str) -> Option<(u64, String)> {
        let claims = decode::<Claims>(token, &self.verifying, &self.validation)
            .ok()?
            .claims;
        if claims.kind != "user"
            || claims.openid.is_empty()
            || claims.sid.is_empty()
            || claims.iat <= 0
            || claims.iat > OffsetDateTime::now_utc().unix_timestamp()
            || !claims.sub.bytes().all(|byte| byte.is_ascii_digit())
        {
            return None;
        }
        let id = claims.sub.parse::<u64>().ok().filter(|id| *id != 0)?;
        Some((id, claims.sid))
    }
}
