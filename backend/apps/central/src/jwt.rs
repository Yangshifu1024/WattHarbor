//! 用户与管理员共用 HS256 实现，各自使用独立身份声明。

use anyhow::{Result, ensure};
use jsonwebtoken::{Algorithm, DecodingKey, EncodingKey, Header, Validation, decode, encode};
use serde::{Deserialize, Serialize};
use time::OffsetDateTime;

pub const ACCESS_SECONDS: i64 = 900;
pub const ADMIN_ACCESS_SECONDS: i64 = 8 * 3600;

pub struct Jwt {
    signing: EncodingKey,
    verifying: DecodingKey,
    validation: Validation,
}

#[derive(Clone, Copy, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Kind {
    User,
    Admin,
}

#[derive(Clone, Serialize, Deserialize)]
struct Claims {
    sub: String,
    kind: Kind,
    #[serde(skip_serializing_if = "Option::is_none")]
    openid: Option<String>,
    sid: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    role_ids: Option<Vec<u64>>,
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
            signing: EncodingKey::from_secret(secret.as_bytes())?,
            verifying: DecodingKey::from_secret(secret.as_bytes())?,
            validation,
        })
    }

    pub fn sign_user(
        &self,
        id: u64,
        openid: &str,
        sid: &str,
    ) -> jsonwebtoken::errors::Result<String> {
        self.sign(id, Kind::User, Some(openid.to_owned()), sid, None)
    }

    pub fn sign_admin(
        &self,
        id: u64,
        role: u64,
        sid: &str,
    ) -> jsonwebtoken::errors::Result<String> {
        self.sign(id, Kind::Admin, None, sid, Some(vec![role]))
    }

    fn sign(
        &self,
        id: u64,
        kind: Kind,
        openid: Option<String>,
        sid: &str,
        role_ids: Option<Vec<u64>>,
    ) -> jsonwebtoken::errors::Result<String> {
        let iat = OffsetDateTime::now_utc().unix_timestamp();
        let seconds = match kind {
            Kind::User => ACCESS_SECONDS,
            Kind::Admin => ADMIN_ACCESS_SECONDS,
        };
        encode(
            &Header::new(Algorithm::HS256),
            &Claims {
                sub: id.to_string(),
                kind,
                openid,
                sid: sid.to_owned(),
                role_ids,
                iat,
                exp: iat + seconds,
            },
            &self.signing,
        )
    }

    /// 校验签名、有效期和令牌来源。账号、会话和权限均须另行实时检查。
    pub fn verify(&self, token: &str, kind: Kind) -> Option<(u64, String)> {
        let claims = decode::<Claims>(token, &self.verifying, &self.validation)
            .ok()?
            .claims;
        let has_openid = claims
            .openid
            .as_ref()
            .is_some_and(|openid| !openid.is_empty());
        if claims.kind != kind
            || has_openid != (kind == Kind::User)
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn signs_and_verifies_user_and_admin_tokens_separately() {
        let jwt = Jwt::new("0123456789abcdef0123456789abcdef").expect("valid jwt secret");
        let user_token = jwt
            .sign_user(42, "openid-1", "sid-u")
            .expect("sign user token");
        assert_eq!(
            jwt.verify(&user_token, Kind::User),
            Some((42, "sid-u".into()))
        );
        assert_eq!(jwt.verify(&user_token, Kind::Admin), None);

        let admin_token = jwt.sign_admin(7, 1, "sid-a").expect("sign admin token");
        assert_eq!(
            jwt.verify(&admin_token, Kind::Admin),
            Some((7, "sid-a".into()))
        );
        assert_eq!(jwt.verify(&admin_token, Kind::User), None);
    }
}
