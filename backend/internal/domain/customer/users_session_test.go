package customer

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/identity/session"
	"wattharbor/internal/domain/identity/token"
)

func TestRequireUserMatchesSessionUID(t *testing.T) {
	sqlDB := openUserSessionDB(t)
	if _, err := sqlDB.Exec(`INSERT INTO user (id, status) VALUES (42, 'active'), (7, 'frozen')`); err != nil {
		t.Fatalf("插入用户失败: %v", err)
	}
	jwtSvc := newSessionJWT(t)
	cache, store := startSessionRedis(t)

	sid := "sid-match-000000000"
	store.set(UserLayout.KeyPrefix+sid, sessionJSON(t, 42, "openid-1"))
	tokenOK, err := jwtSvc.SignUser(42, "openid-1", sid)
	if err != nil {
		t.Fatalf("签发匹配令牌失败: %v", err)
	}
	uid, kind := RequireUser(context.Background(), sqlDB, cache, jwtSvc, "Bearer "+tokenOK)
	if kind != AuthErrNone || uid != 42 {
		t.Fatalf("uid 一致且账号有效应通过: uid=%d kind=%v", uid, kind)
	}

	store.set(UserLayout.KeyPrefix+sid, sessionJSON(t, 99, "openid-1"))
	uid, kind = RequireUser(context.Background(), sqlDB, cache, jwtSvc, "Bearer "+tokenOK)
	if kind != AuthErrInvalidToken || uid != 0 {
		t.Fatalf("会话 uid 与令牌 sub 不一致应未登录: uid=%d kind=%v", uid, kind)
	}

	frozenSID := "sid-frozen-00000000"
	store.set(UserLayout.KeyPrefix+frozenSID, sessionJSON(t, 7, "openid-7"))
	frozenTok, err := jwtSvc.SignUser(7, "openid-7", frozenSID)
	if err != nil {
		t.Fatalf("签发冻结令牌失败: %v", err)
	}
	uid, kind = RequireUser(context.Background(), sqlDB, cache, jwtSvc, "Bearer "+frozenTok)
	if kind != AuthErrFrozen || uid != 0 {
		t.Fatalf("冻结账号仍应拒绝: uid=%d kind=%v", uid, kind)
	}

	down := goredis.NewClient(&goredis.Options{
		Addr:         "127.0.0.1:1",
		Protocol:     2,
		DialTimeout:  200 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		WriteTimeout: 200 * time.Millisecond,
		MaxRetries:   -1,
	})
	t.Cleanup(func() { _ = down.Close() })
	uid, kind = RequireUser(context.Background(), sqlDB, down, jwtSvc, "Bearer "+tokenOK)
	if kind != AuthErrSessionUnavailable || uid != 0 {
		t.Fatalf("Redis 故障应不可用而不是只信 JWT: uid=%d kind=%v", uid, kind)
	}
}

func openUserSessionDB(t *testing.T) *sql.DB {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if _, err := sqlDB.Exec(`CREATE TABLE user (
		id INTEGER PRIMARY KEY,
		status TEXT NOT NULL,
		deleted_at TEXT NULL
	)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	return sqlDB
}

func newSessionJWT(t *testing.T) *token.Service {
	t.Helper()
	svc, err := token.New("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("JWT 初始化失败: %v", err)
	}
	return svc
}

func sessionJSON(t *testing.T, uid uint64, openID string) string {
	t.Helper()
	raw, err := json.Marshal(StoredSession{UID: session.ExactID(uid), OpenID: openID})
	if err != nil {
		t.Fatalf("编码会话失败: %v", err)
	}
	return string(raw)
}

type sessionRedis struct {
	mu     sync.Mutex
	values map[string]string
}

func (s *sessionRedis) set(key, value string) {
	s.mu.Lock()
	s.values[key] = value
	s.mu.Unlock()
}

func (s *sessionRedis) get(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[key]
	return v, ok
}

func startSessionRedis(t *testing.T) (*goredis.Client, *sessionRedis) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听 Redis 桩失败: %v", err)
	}
	store := &sessionRedis{values: map[string]string{}}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveSessionRedis(conn, store)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })

	client := goredis.NewClient(&goredis.Options{
		Addr:            ln.Addr().String(),
		Protocol:        2,
		DisableIdentity: true,
		MaxRetries:      -1,
	})
	t.Cleanup(func() { _ = client.Close() })
	return client, store
}

func serveSessionRedis(conn net.Conn, store *sessionRedis) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	for {
		args, err := readRESPArray(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			return
		}
		switch strings.ToUpper(args[0]) {
		case "PING":
			_, _ = conn.Write([]byte("+PONG\r\n"))
		case "HELLO":
			_, _ = conn.Write([]byte("-ERR unknown command\r\n"))
		case "GET":
			if len(args) < 2 {
				_, _ = conn.Write([]byte("$-1\r\n"))
				continue
			}
			if value, ok := store.get(args[1]); ok {
				_, _ = conn.Write([]byte("$" + strconv.Itoa(len(value)) + "\r\n" + value + "\r\n"))
				continue
			}
			_, _ = conn.Write([]byte("$-1\r\n"))
		case "QUIT":
			_, _ = conn.Write([]byte("+OK\r\n"))
			return
		default:
			_, _ = conn.Write([]byte("+OK\r\n"))
		}
	}
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	header, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	header = strings.TrimRight(header, "\r\n")
	if !strings.HasPrefix(header, "*") {
		return nil, io.ErrUnexpectedEOF
	}
	n, err := strconv.Atoi(header[1:])
	if err != nil || n < 0 {
		return nil, io.ErrUnexpectedEOF
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		lenLine, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		lenLine = strings.TrimRight(lenLine, "\r\n")
		if !strings.HasPrefix(lenLine, "$") {
			return nil, io.ErrUnexpectedEOF
		}
		size, err := strconv.Atoi(lenLine[1:])
		if err != nil || size < 0 {
			return nil, io.ErrUnexpectedEOF
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}
