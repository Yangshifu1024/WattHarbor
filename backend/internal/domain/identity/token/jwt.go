// Package token 提供用户与管理后台共用的 HS256 JWT 签发与严格校验。
// 用户声明必须包含非空 openid，管理员声明必须不含 openid 且包含 role_ids，二者严格隔离。
package token

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	// AccessSeconds 用户端访问令牌有效期（秒）：15 分钟。
	AccessSeconds int64 = 900
	// AdminAccessSeconds 后台管理端访问令牌有效期（秒）：8 小时。
	AdminAccessSeconds int64 = 8 * 3600
)

// Kind 区分令牌归属端，防止用户端与管理端令牌混用。
type Kind string

const (
	KindUser  Kind = "user"
	KindAdmin Kind = "admin"
)

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

type claims struct {
	Sub     string   `json:"sub"`
	Kind    Kind     `json:"kind"`
	OpenID  *string  `json:"openid,omitempty"`
	SID     string   `json:"sid"`
	RoleIDs []uint64 `json:"role_ids,omitempty"`
	IAT     int64    `json:"iat"`
	EXP     int64    `json:"exp"`
}

// Service 封装 HS256 密钥及无宽限期校验器。
type Service struct {
	secret []byte
	now    func() time.Time
}

// New 使用至少 32 字节的密钥构造 JWT 服务。
func New(secret string) (*Service, error) {
	if len(secret) < 32 {
		return nil, errors.New("JWT_SECRET 至少需要 32 字节")
	}
	return &Service{
		secret: []byte(secret),
		now:    func() time.Time { return time.Now().UTC() },
	}, nil
}

// SignUser 签发用户端访问令牌（15 分钟），写入非空 openid 与会话 ID。
func (s *Service) SignUser(userID uint64, openID, sid string) (string, error) {
	return s.sign(userID, KindUser, &openID, sid, nil)
}

// SignAdmin 签发管理端访问令牌（8 小时），仅写入 role_ids（不写 openid）与会话 ID。
func (s *Service) SignAdmin(adminID, roleID uint64, sid string) (string, error) {
	return s.sign(adminID, KindAdmin, nil, sid, []uint64{roleID})
}

func (s *Service) sign(id uint64, kind Kind, openID *string, sid string, roleIDs []uint64) (string, error) {
	nowUnix := s.now().Unix()
	ttl := AccessSeconds
	if kind == KindAdmin {
		ttl = AdminAccessSeconds
	}
	hdrBytes, err := json.Marshal(header{Alg: "HS256", Typ: "JWT"})
	if err != nil {
		return "", err
	}
	payloadBytes, err := json.Marshal(claims{
		Sub:     strconv.FormatUint(id, 10),
		Kind:    kind,
		OpenID:  openID,
		SID:     sid,
		RoleIDs: roleIDs,
		IAT:     nowUnix,
		EXP:     nowUnix + ttl,
	})
	if err != nil {
		return "", err
	}
	encodedHdr := base64.RawURLEncoding.EncodeToString(hdrBytes)
	encodedPayload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	signingInput := encodedHdr + "." + encodedPayload
	mac := hmac.New(sha256.New, s.secret)
	_, _ = mac.Write([]byte(signingInput))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return signingInput + "." + sig, nil
}

// Verify 校验 HS256 签名、有效期、签发时刻、身份种类及非零十进制主键；返回 (账号 ID, sid, ok)。
// 账号状态、会话版本与有效权限仍须在服务端实时查库核对。
func (s *Service) Verify(token string, expectedKind Kind) (uint64, string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return 0, "", false
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return 0, "", false
	}
	var h header
	if err := json.Unmarshal(hdrRaw, &h); err != nil || h.Alg != "HS256" {
		return 0, "", false
	}
	sigRaw, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return 0, "", false
	}
	mac := hmac.New(sha256.New, s.secret)
	_, _ = mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(mac.Sum(nil), sigRaw) {
		return 0, "", false
	}

	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return 0, "", false
	}
	var c claims
	if err := json.Unmarshal(payloadRaw, &c); err != nil {
		return 0, "", false
	}

	nowUnix := s.now().Unix()
	if c.EXP <= nowUnix {
		return 0, "", false
	}
	hasOpenID := c.OpenID != nil && *c.OpenID != ""
	if c.Kind != expectedKind ||
		hasOpenID != (expectedKind == KindUser) ||
		c.SID == "" ||
		c.IAT <= 0 ||
		c.IAT > nowUnix ||
		c.Sub == "" {
		return 0, "", false
	}
	for i := 0; i < len(c.Sub); i++ {
		if c.Sub[i] < '0' || c.Sub[i] > '9' {
			return 0, "", false
		}
	}
	id, err := strconv.ParseUint(c.Sub, 10, 64)
	if err != nil || id == 0 {
		return 0, "", false
	}
	return id, c.SID, true
}
