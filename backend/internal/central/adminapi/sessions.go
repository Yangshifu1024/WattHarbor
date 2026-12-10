package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/rate"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/session"
)

const (
	adminMFATTL         = 300 * time.Second
	adminRateBurstLimit = 5
)

var (
	errAuthRateLimited = errors.New("认证请求过于频繁")

	adminSessionLayout = session.Layout{
		KeyPrefix:   "admin:session:",
		TokenPrefix: "ART_",
		ExactFields: []string{"uid", "version"},
	}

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
	cache        *goredis.Client
	fallbackOnce sync.Once
	fallbackApp  *laravel.App
}

func newAdminSessionStore(cache *goredis.Client) *adminSessionStore {
	return &adminSessionStore{cache: cache}
}

func hasCacheScope(ctx context.Context) (ok bool) {
	if ctx == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return cache.From(ctx) != nil
}

// rateContext 确保 go.laravel.com/rate 始终拿到有效的缓存作用域：
// 线上经 server.NewApp 注入 Redis Store；无 App 上下文的单元测试回退至服务级内存 Store。
func (s *adminSessionStore) rateContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if hasCacheScope(ctx) {
		return ctx
	}
	s.fallbackOnce.Do(func() {
		app, err := laravel.New(laravel.Options{
			Env: config.NewEnv(map[string]string{
				"APP_ENV":     "testing",
				"APP_KEY":     "base64:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
				"LOG_CHANNEL": "stderr",
			}),
			Cache: cache.NewMemoryStore(),
		})
		if err == nil {
			s.fallbackApp = app
		}
	})
	if s.fallbackApp != nil {
		return s.fallbackApp.Context(ctx)
	}
	return ctx
}

func loginRateKey(ip string) string {
	return "admin:login-rate:" + ip
}

func (s *adminSessionStore) CheckRate(ctx context.Context, ip string) error {
	_, err := rate.Check(s.rateContext(ctx), loginRateKey(ip), rate.PerMinute(adminRateBurstLimit))
	if err == nil {
		return nil
	}
	var tooMany *rate.TooManyAttemptsError
	if errors.As(err, &tooMany) {
		return errAuthRateLimited
	}
	return err
}

func (s *adminSessionStore) HitRate(ctx context.Context, ip string) {
	_ = rate.Hit(s.rateContext(ctx), loginRateKey(ip), rate.PerMinute(adminRateBurstLimit))
}

func (s *adminSessionStore) ClearRate(ctx context.Context, ip string) {
	_ = rate.Clear(s.rateContext(ctx), loginRateKey(ip))
}

func (s *adminSessionStore) AttemptSettingsRate(ctx context.Context, adminID uint64) error {
	return s.attemptAccountRate(ctx, fmt.Sprintf("admin:mfa-settings:rate:%d", adminID))
}

func (s *adminSessionStore) attemptAccountRate(ctx context.Context, key string) error {
	_, err := rate.Attempt(s.rateContext(ctx), key, rate.PerMinute(adminRateBurstLimit))
	if err == nil {
		return nil
	}
	var tooMany *rate.TooManyAttemptsError
	if errors.As(err, &tooMany) {
		return errSettingsRate
	}
	return errSettingsUnavailable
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
