// Package redis 提供连接缓存与 Stream 实例的复用客户端及探活封装。
package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Connect 解析 Redis 连接串并建立带有限连接、读写超时及自动重试的客户端。
// 入参 rawURL 须符合 redis:// 或 rediss:// 格式；返回已通过 PING 验证的客户端。
func Connect(ctx context.Context, rawURL string) (*goredis.Client, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("Redis URL 不能为空")
	}
	opts, err := goredis.ParseURL(trimmed)
	if err != nil {
		return nil, errors.New("Redis URL 配置无效")
	}
	opts.DialTimeout = 2 * time.Second
	opts.ReadTimeout = 2 * time.Second
	opts.WriteTimeout = 2 * time.Second
	opts.MaxRetries = 3

	client := goredis.NewClient(opts)
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := Ping(pingCtx, client); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("连接 Redis 失败: %w", err)
	}
	return client, nil
}

// Ping 对 Redis 实例发送 PING 并校验响应必须为 PONG。
func Ping(ctx context.Context, client *goredis.Client) error {
	if client == nil {
		return errors.New("Redis 客户端未初始化")
	}
	reply, err := client.Ping(ctx).Result()
	if err != nil {
		return fmt.Errorf("Redis PING 失败: %w", err)
	}
	if reply != "PONG" {
		return fmt.Errorf("Redis PING 返回异常响应: %s", reply)
	}
	return nil
}
