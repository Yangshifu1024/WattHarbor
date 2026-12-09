// Package centralclient 提供 Gateway 访问 Central 内部启停授权接口的客户端。
package centralclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"wattharbor/internal/platform/serviceclient"
)

const maxAuthBodyBytes = 4 << 20

// Client 封装向固定 Central 内网根地址发起授权检查的 HTTP 客户端。
type Client struct {
	inner *serviceclient.Client
}

// New 创建并校验 Central 内网授权客户端；base 为纯 HTTP(S) 根地址，token 为共享服务令牌。
func New(base, token string) (*Client, error) {
	inner, err := serviceclient.New(base, token)
	if err != nil {
		return nil, fmt.Errorf("装配 Central 授权客户端: %w", err)
	}
	return &Client{inner: inner}, nil
}

type authReply struct {
	Code int64           `json:"code"`
	Data json.RawMessage `json:"data"`
}

// Authorization 查询 Central 内部启停授权接口 `/api/v1/internal/charge-orders/{order}/{action}`。
// 当返回 404/409 或业务码非零或 data 为空时返回 (false, nil)；依赖或网络故障返回错误。
func Authorization(ctx context.Context, c *Client, order, action string, userID *uint64, dst any) (bool, error) {
	if c == nil || c.inner == nil {
		return false, fmt.Errorf("Central 授权客户端未初始化")
	}
	if order == "" || len(order) > 64 || strings.ContainsAny(order, "/?#") {
		return false, nil
	}
	var q url.Values
	if userID != nil {
		q = url.Values{}
		q.Set("user_id", strconv.FormatUint(*userID, 10))
	}
	req, err := c.inner.BuildRequest(
		ctx,
		http.MethodGet,
		[]string{"api", "v1", "internal", "charge-orders", order, action},
		q,
		nil,
	)
	if err != nil {
		return false, err
	}
	resp, err := c.inner.Send(req)
	if err != nil {
		return false, fmt.Errorf("Central 授权请求失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusConflict {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("Central 授权返回 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAuthBodyBytes+1))
	if err != nil {
		return false, fmt.Errorf("读取 Central 授权响应失败: %w", err)
	}
	if int64(len(body)) > maxAuthBodyBytes {
		return false, serviceclient.ErrResponseTooLarge
	}
	var reply authReply
	if err := json.Unmarshal(body, &reply); err != nil {
		return false, fmt.Errorf("无法解码 Central 授权响应: %w", err)
	}
	trimmed := strings.TrimSpace(string(reply.Data))
	if reply.Code != 0 || trimmed == "" || trimmed == "null" {
		return false, nil
	}
	if dst != nil {
		if err := json.Unmarshal(reply.Data, dst); err != nil {
			return false, fmt.Errorf("无法解码 Central 授权载荷: %w", err)
		}
	}
	return true, nil
}
