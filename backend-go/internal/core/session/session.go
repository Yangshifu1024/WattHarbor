// Package session 实现用户与管理后台共用的 Redis 会话及刷新令牌轮换机制，
// 与既有 Lua 脚本及大整数十进制字符串 JSON 表示保持完全兼容。
package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// TTL 为刷新会话有效期：7 天。
const TTL = 7 * 24 * time.Hour

var (
	// ErrInvalid 表示刷新令牌格式无效、已失效、已轮换或被撤销。
	ErrInvalid = errors.New("刷新令牌无效")

	// rotateScript 轮换前从原始 JSON 读取旧整数用户号，避免 Lua cjson 舍入大整数；返回轮换前记录。
	rotateScript = goredis.NewScript(`
local value = redis.call('GET', KEYS[1])
if not value then return false end
local record = cjson.decode(value)
if record.digest ~= ARGV[1] then return false end
for i = 3, #ARGV do
  local field = ARGV[i]
  if type(record[field]) == 'number' then
    local original = string.match(value, '"' .. field .. '"%s*:%s*(%d+)%s*[,}]')
    if not original then return false end
    record[field] = original
  end
end
record.digest = ARGV[2]
record.previous = record.previous or {}
table.insert(record.previous, ARGV[1])
if #record.previous > 32 then table.remove(record.previous, 1) end
redis.call('SET', KEYS[1], cjson.encode(record), 'KEEPTTL')
return value
`)

	// revokeScript 当前刷新令牌和历史摘要均可注销会话；核对与删除原子执行。
	revokeScript = goredis.NewScript(`
local value = redis.call('GET', KEYS[1])
if not value then return 0 end
local record = cjson.decode(value)
if record.digest == ARGV[1] then redis.call('DEL', KEYS[1]); return 1 end
for _, digest in ipairs(record.previous or {}) do
  if digest == ARGV[1] then redis.call('DEL', KEYS[1]); return 1 end
end
return 0
`)
)

// ExactID 以十进制字符串在 JSON 中序列化/反序列化，同时兼容旧数字形式；
// 防止 64 位整数在 Redis Lua / 前端 JSON 解析中发生双精度舍入。
type ExactID uint64

// MarshalJSON 将 ID 编码为十进制字符串。
func (id ExactID) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatUint(uint64(id), 10))
}

// UnmarshalJSON 兼容十进制字符串与传统整型数字两种 JSON 表示。
func (id *ExactID) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" || trimmed == "" {
		*id = 0
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		if s == "" {
			return errors.New("会话整数不能为空")
		}
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return errors.New("会话整数无效")
			}
		}
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return errors.New("会话整数超出范围")
		}
		*id = ExactID(v)
		return nil
	}
	v, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil {
		return errors.New("会话整数无效")
	}
	*id = ExactID(v)
	return nil
}

// Layout 定义特定端（user 或 admin）的 Redis 键前缀与令牌前缀。
type Layout struct {
	KeyPrefix   string
	TokenPrefix string
	ExactFields []string
}

// Rotated 表示刷新轮换成功后的会话状态与新刷新令牌。
type Rotated[T any] struct {
	Record  T
	SID     string
	Refresh string
}

// key 返回会话在 Redis 中的完整键名。
func (l Layout) key(sid string) string {
	return l.KeyPrefix + sid
}

// Create 生成新 sid 与刷新密钥，写入 7 天 Redis 会话记录并返回 (sid, 完整刷新令牌)。
func (l Layout) Create(ctx context.Context, cache *goredis.Client, identity any) (string, string, error) {
	sid, err := RandomToken(16)
	if err != nil {
		return "", "", err
	}
	secret, err := RandomToken(32)
	if err != nil {
		return "", "", err
	}
	rawIdentity, err := json.Marshal(identity)
	if err != nil {
		return "", "", err
	}
	var payload map[string]any
	if err := json.Unmarshal(rawIdentity, &payload); err != nil {
		return "", "", err
	}
	payload["digest"] = Digest(secret)
	recordBytes, err := json.Marshal(payload)
	if err != nil {
		return "", "", err
	}
	if err := cache.Set(ctx, l.key(sid), string(recordBytes), TTL).Err(); err != nil {
		return "", "", err
	}
	return sid, fmt.Sprintf("%s%s.%s", l.TokenPrefix, sid, secret), nil
}

// Rotate 使用 Lua 脚本原子校验旧密钥摘要并轮换为新密钥，保留至多 32 个历史摘要。
func Rotate[T any](ctx context.Context, l Layout, cache *goredis.Client, token string) (*Rotated[T], error) {
	sid, oldSecret, err := l.Parse(token)
	if err != nil {
		return nil, err
	}
	newSecret, err := RandomToken(32)
	if err != nil {
		return nil, err
	}
	args := make([]any, 0, 2+len(l.ExactFields))
	args = append(args, Digest(oldSecret), Digest(newSecret))
	for _, f := range l.ExactFields {
		args = append(args, f)
	}
	rawVal, err := rotateScript.Run(ctx, cache, []string{l.key(sid)}, args...).Result()
	if err != nil {
		if errors.Is(err, goredis.Nil) {
			return nil, ErrInvalid
		}
		return nil, err
	}
	strVal, ok := rawVal.(string)
	if !ok || strVal == "" {
		return nil, ErrInvalid
	}
	var rec T
	if err := json.Unmarshal([]byte(strVal), &rec); err != nil {
		return nil, err
	}
	return &Rotated[T]{
		Record:  rec,
		SID:     sid,
		Refresh: fmt.Sprintf("%s%s.%s", l.TokenPrefix, sid, newSecret),
	}, nil
}

// Revoke 校验刷新令牌当前或历史摘要后原子删除会话记录。
func (l Layout) Revoke(ctx context.Context, cache *goredis.Client, token string) error {
	sid, secret, err := l.Parse(token)
	if err != nil {
		return err
	}
	res, err := revokeScript.Run(ctx, cache, []string{l.key(sid)}, Digest(secret)).Int64()
	if err != nil {
		return err
	}
	if res != 1 {
		return ErrInvalid
	}
	return nil
}

// Exists 检查会话 ID 是否仍存在于 Redis。
func (l Layout) Exists(ctx context.Context, cache *goredis.Client, sid string) (bool, error) {
	n, err := cache.Exists(ctx, l.key(sid)).Result()
	return n > 0, err
}

// Read 从 Redis 读取并反序列化当前会话记录；不存在时返回 (zero, false, nil)。
func Read[T any](ctx context.Context, l Layout, cache *goredis.Client, sid string) (T, bool, error) {
	var zero T
	raw, err := cache.Get(ctx, l.key(sid)).Result()
	if errors.Is(err, goredis.Nil) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	if err := json.Unmarshal([]byte(raw), &zero); err != nil {
		return zero, false, err
	}
	return zero, true, nil
}

// Remove 直接按 sid 删除会话记录。
func (l Layout) Remove(ctx context.Context, cache *goredis.Client, sid string) error {
	return cache.Del(ctx, l.key(sid)).Err()
}

// Parse 校验刷新令牌格式与 base64url 编码（与历史 Go/Rust 行为对齐，允许末尾非零比特）。
func (l Layout) Parse(token string) (string, string, error) {
	rest, ok := strings.CutPrefix(token, l.TokenPrefix)
	if !ok {
		return "", "", ErrInvalid
	}
	sid, secret, ok := strings.Cut(rest, ".")
	if !ok || len(sid) != 22 || len(secret) != 43 {
		return "", "", ErrInvalid
	}
	if _, err := base64.RawURLEncoding.DecodeString(sid); err != nil {
		return "", "", ErrInvalid
	}
	if _, err := base64.RawURLEncoding.DecodeString(secret); err != nil {
		return "", "", ErrInvalid
	}
	return sid, secret, nil
}

// RandomToken 生成 byteLen 字节安全随机数据并编码为无填充 URL-safe Base64。
func RandomToken(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Digest 返回刷新密钥的 SHA-256 小写十六进制摘要。
func Digest(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
