package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/session"
)

const (
	adminMFATTL = 300 * time.Second
)

var (
	errAuthRateLimited = errors.New("认证请求过于频繁")

	adminSessionLayout = session.Layout{
		KeyPrefix:   "admin:session:",
		TokenPrefix: "ART_",
		ExactFields: []string{"uid", "version"},
	}

	checkRateScript = goredis.NewScript(
		"local n=redis.call('INCR',KEYS[1]); if n==1 then redis.call('EXPIRE',KEYS[1],60) end; return n",
	)
	compareDeleteScript = goredis.NewScript(
		"if redis.call('GET',KEYS[1]) == ARGV[1] then return redis.call('DEL',KEYS[1]) end; return 0",
	)
)

type mfaChallenge struct {
	Identity identity.AdminIdentity
	Key      string
	Raw      string
}

type adminSessionStore struct {
	cache *goredis.Client
}

func newAdminSessionStore(cache *goredis.Client) *adminSessionStore {
	return &adminSessionStore{cache: cache}
}

func (s *adminSessionStore) CheckRate(ctx context.Context, ip string) error {
	count, err := s.CountAttempt(ctx, "admin:login-rate:"+ip)
	if err != nil {
		return err
	}
	if count > 5 {
		return errAuthRateLimited
	}
	return nil
}

func (s *adminSessionStore) CountAttempt(ctx context.Context, key string) (int64, error) {
	return checkRateScript.Run(ctx, s.cache, []string{key}).Int64()
}

func (s *adminSessionStore) Create(ctx context.Context, ident identity.AdminIdentity) (string, string, error) {
	return adminSessionLayout.Create(ctx, s.cache, ident)
}

func (s *adminSessionStore) Rotate(ctx context.Context, token string) (*session.Rotated[identity.AdminIdentity], error) {
	rot, err := session.Rotate[identity.AdminIdentity](ctx, adminSessionLayout, s.cache, token)
	if errors.Is(err, session.ErrInvalid) {
		return nil, identity.ErrCredentials
	}
	return rot, err
}

func (s *adminSessionStore) Revoke(ctx context.Context, token string) {
	_ = adminSessionLayout.Revoke(ctx, s.cache, token)
}

func (s *adminSessionStore) Remove(ctx context.Context, sid string) error {
	return adminSessionLayout.Remove(ctx, s.cache, sid)
}

func (s *adminSessionStore) Exists(ctx context.Context, sid string) (bool, error) {
	return adminSessionLayout.Exists(ctx, s.cache, sid)
}

func (s *adminSessionStore) Matches(ctx context.Context, sid string, adminID, version uint64) (bool, error) {
	rec, ok, err := session.Read[identity.AdminIdentity](ctx, adminSessionLayout, s.cache, sid)
	if err != nil || !ok {
		return false, err
	}
	return uint64(rec.UID) == adminID && uint64(rec.Version) == version, nil
}

func (s *adminSessionStore) BeginMFA(ctx context.Context, ident identity.AdminIdentity) (string, error) {
	token, err := session.RandomToken(32)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(ident)
	if err != nil {
		return "", err
	}
	if err := s.cache.Set(ctx, "admin:mfa:"+token, string(raw), adminMFATTL).Err(); err != nil {
		return "", err
	}
	return token, nil
}

func (s *adminSessionStore) ResolveMFA(ctx context.Context, token string) (*mfaChallenge, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return nil, identity.ErrChallenge
	}
	key := "admin:mfa:" + trimmed
	raw, err := s.cache.Get(ctx, key).Result()
	if errors.Is(err, goredis.Nil) {
		return nil, identity.ErrChallenge
	}
	if err != nil {
		return nil, err
	}
	var ident identity.AdminIdentity
	if err := json.Unmarshal([]byte(raw), &ident); err != nil || ident.UID == 0 {
		return nil, identity.ErrChallenge
	}
	return &mfaChallenge{Identity: ident, Key: key, Raw: raw}, nil
}

func (s *adminSessionStore) ConsumeMFA(ctx context.Context, ch *mfaChallenge) error {
	deleted, err := s.CompareDelete(ctx, ch.Key, ch.Raw)
	if err != nil {
		return err
	}
	if !deleted {
		return identity.ErrChallenge
	}
	return nil
}

func (s *adminSessionStore) CompareDelete(ctx context.Context, key, raw string) (bool, error) {
	res, err := compareDeleteScript.Run(ctx, s.cache, []string{key}, raw).Int64()
	if err != nil {
		return false, err
	}
	return res == 1, nil
}
