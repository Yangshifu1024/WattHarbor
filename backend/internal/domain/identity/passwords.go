// Package identity 提供后台与用户通用的口令哈希（限并发 bcrypt）、RFC 6238 TOTP、受信任代理 IP 解析、
// 管理员会话资料装载以及与 shipfastlabs/grant 协同的权限/财务双签校验。
package identity

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238 TOTP 标准要求使用 HMAC-SHA1
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/sync/semaphore"
)

var (
	// ErrBlocking 表示 bcrypt 并发信号量不可用或口令长度超限。
	ErrBlocking = errors.New("口令运算服务不可用")
	// ErrPasswordTooLong 表示口令超过 bcrypt 72 字节上限。
	ErrPasswordTooLong = errors.New("密码长度不能超过 72 字节")
)

// Passwords 使用有界信号量限制并发 bcrypt 哈希/校验核数，避免 CPU 饱和或请求取消泄漏池算力。
type Passwords struct {
	sem *semaphore.Weighted
}

// NewPasswords 构造最多占用 min(GOMAXPROCS, 8) 个并发槽位的口令器。
func NewPasswords() *Passwords {
	limit := min(max(runtime.GOMAXPROCS(0), 1), 8)
	return &Passwords{sem: semaphore.NewWeighted(int64(limit))}
}

// Hash 生成 bcrypt 默认开销哈希；超过 72 字节返回 ErrPasswordTooLong。
func (p *Passwords) Hash(ctx context.Context, password string) (string, error) {
	if len(password) > 72 {
		return "", ErrPasswordTooLong
	}
	if err := p.sem.Acquire(ctx, 1); err != nil {
		return "", ErrBlocking
	}
	defer p.sem.Release(1)

	hashed, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", ErrBlocking
	}
	return string(hashed), nil
}

// Verify 在受控并发槽位中校验明文口令与 bcrypt 哈希是否匹配。
func (p *Passwords) Verify(ctx context.Context, password, hash string) (bool, error) {
	if password == "" || hash == "" {
		return false, nil
	}
	if err := p.sem.Acquire(ctx, 1); err != nil {
		return false, ErrBlocking
	}
	defer p.sem.Release(1)

	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil, nil
}

// NewTOTPSecret 生成 20 字节随机密钥并编码为无填充大写 Base32（32 字符）。
func NewTOTPSecret() (string, error) {
	var raw [20]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:]), nil
}

// TOTPCode 计算给定 UTC 时刻对应的 6 位 RFC 6238 SHA1 验证码。
func TOTPCode(secret string, now time.Time) (string, bool) {
	key, ok := decodeBase32Secret(secret)
	if !ok {
		return "", false
	}
	ts := now.UTC().Unix()
	if ts < 0 {
		return "", false
	}
	step := uint64(ts) / 30
	return generateHOTP(key, step), true
}

// TOTPStep 在 [-1, 0, +1] 三个 30 秒时间步窗口内按恒定时间比对 6 位验证码；
// 若命中则返回最大匹配时间步，否则返回 (0, false)。
func TOTPStep(secret, code string, now time.Time) (int64, bool) {
	trimmed := strings.TrimSpace(code)
	if len(trimmed) != 6 {
		return 0, false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return 0, false
		}
	}
	key, ok := decodeBase32Secret(secret)
	if !ok {
		return 0, false
	}
	ts := now.UTC().Unix()
	if ts < 0 {
		return 0, false
	}
	current := ts / 30
	var matched int64
	found := false
	for candidate := current - 1; candidate <= current+1; candidate++ {
		if candidate < 0 {
			continue
		}
		expected := generateHOTP(key, uint64(candidate))
		if subtle.ConstantTimeCompare([]byte(expected), []byte(trimmed)) == 1 {
			matched = candidate
			found = true
		}
	}
	return matched, found
}

// OTPAuthURI 构造标准 Google Authenticator / TOTP 绑定 URI。
func OTPAuthURI(username, secret string) string {
	u := url.URL{
		Scheme: "otpauth",
		Host:   "totp",
		Path:   "/WattHarbor:" + username,
	}
	q := u.Query()
	q.Set("algorithm", "SHA1")
	q.Set("digits", "6")
	q.Set("issuer", "WattHarbor")
	q.Set("period", "30")
	q.Set("secret", secret)
	u.RawQuery = q.Encode()
	return u.String()
}

func decodeBase32Secret(secret string) ([]byte, bool) {
	cleaned := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""))
	if cleaned == "" {
		return nil, false
	}
	for i := 0; i < len(cleaned); i++ {
		c := cleaned[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '2' && c <= '7')) {
			return nil, false
		}
	}
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(cleaned)
	if err != nil || len(key) == 0 {
		return nil, false
	}
	return key, true
}

func generateHOTP(key []byte, counter uint64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])
	return fmt.Sprintf("%06d", code%1_000_000)
}
