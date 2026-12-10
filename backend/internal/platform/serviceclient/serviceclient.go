// Package serviceclient 提供受控内网 HTTP 客户端，绑定固定源地址、服务令牌与有限响应体大小。
package serviceclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	connectTimeout = 3 * time.Second
	requestTimeout = 10 * time.Second
)

// ErrResponseTooLarge 表示内部服务响应超过调用方允许的最大字节数上限。
var ErrResponseTooLarge = errors.New("内部服务响应超长")

// BusinessError 表示内部服务返回了非零业务错误码。
type BusinessError struct {
	// Code 为响应信封中的业务状态码。
	Code int64
}

func (e *BusinessError) Error() string {
	return fmt.Sprintf("内部服务返回业务错误 %d", e.Code)
}

// HTTPStatusError 表示内部服务返回了不符合请求预期的 HTTP 状态。
type HTTPStatusError struct {
	StatusCode int
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("内部服务返回 HTTP %d", e.StatusCode)
}

// Client 封装向固定内部服务发起请求所需的安全 HTTP 客户端与服务令牌。
// 禁用代理与自动重定向，所有请求均附带 X-Service-Token。
type Client struct {
	http   *http.Client
	origin *url.URL
	token  string
}

// New 校验并初始化受控内网 HTTP 客户端。
// origin 必须为不带路径、凭据、查询参数和片段的纯 HTTP(S) 根地址；token 不可为空或含换行符。
func New(origin, token string) (*Client, error) {
	parsed, err := url.Parse(strings.TrimSpace(origin))
	if err != nil {
		return nil, errors.New("内部服务地址格式错误")
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" ||
		parsed.User != nil ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return nil, errors.New("内部服务地址必须为 HTTP(S) 根地址")
	}
	parsed.Path = ""
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("服务令牌不是有效的请求头")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = (&netDialerWithTimeout{timeout: connectTimeout}).DialContext

	httpClient := &http.Client{
		Transport: transport,
		Timeout:   requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &Client{
		http:   httpClient,
		origin: parsed,
		token:  token,
	}, nil
}

// BuildRequest 按路径段转义构造内部服务请求并附加 X-Service-Token，防止业务编号改写路径或注入查询串。
func (c *Client) BuildRequest(ctx context.Context, method string, segments []string, query url.Values, body io.Reader) (*http.Request, error) {
	u := *c.origin
	escaped := make([]string, 0, len(segments))
	for _, seg := range segments {
		escaped = append(escaped, url.PathEscape(seg))
	}
	u.RawPath = "/" + strings.Join(escaped, "/")
	u.Path = "/" + strings.Join(segments, "/")
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, errors.New("构造内部服务请求失败")
	}
	req.Header.Set("X-Service-Token", c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// Send 执行内部请求并隐藏请求 URL，避免将业务编号或内部地址泄露到上游错误文本中。
func (c *Client) Send(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		var uErr *url.Error
		if errors.As(err, &uErr) {
			return nil, fmt.Errorf("内部服务请求失败: %w", uErr.Err)
		}
		return nil, fmt.Errorf("内部服务请求失败: %w", err)
	}
	return resp, nil
}

type envelope[T any] struct {
	Code int64 `json:"code"`
	Data *T    `json:"data"`
}

// DoJSON 发起请求并在 HTTP 2xx 且业务码为 0 时解码 data 到泛型目标类型；响应上限默认 4 MiB。
func DoJSON[T any](ctx context.Context, c *Client, method string, segments []string, query url.Values, payload any) (T, error) {
	var zero T
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return zero, fmt.Errorf("编码内部请求载荷失败: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := c.BuildRequest(ctx, method, segments, query, body)
	if err != nil {
		return zero, err
	}
	resp, err := c.Send(req)
	if err != nil {
		return zero, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return zero, &HTTPStatusError{StatusCode: resp.StatusCode}
	}
	return BoundedJSON[T](resp, resp.StatusCode, 4<<20)
}

// BoundedJSON 校验期望状态码、按 maxBytes 限制读取大小，并解码统一信封中的 data 字段。
func BoundedJSON[T any](resp *http.Response, expectedStatus int, maxBytes int64) (T, error) {
	var zero T
	if resp.StatusCode != expectedStatus {
		return zero, &HTTPStatusError{StatusCode: resp.StatusCode}
	}
	env, err := BoundedDecode[envelope[T]](resp, maxBytes)
	if err != nil {
		return zero, err
	}
	if env.Code != 0 {
		return zero, &BusinessError{Code: env.Code}
	}
	if env.Data == nil {
		return zero, errors.New("内部服务响应缺少 data")
	}
	return *env.Data, nil
}

// BoundedDecode 在 maxBytes 上限内读取 HTTP 响应体并解码 JSON，超过上限返回 ErrResponseTooLarge。
func BoundedDecode[T any](resp *http.Response, maxBytes int64) (T, error) {
	var zero T
	if resp.ContentLength > maxBytes {
		return zero, ErrResponseTooLarge
	}
	limited := io.LimitReader(resp.Body, maxBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return zero, fmt.Errorf("读取内部服务响应失败: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return zero, ErrResponseTooLarge
	}
	var dst T
	if err := json.Unmarshal(raw, &dst); err != nil {
		return zero, fmt.Errorf("内部服务响应无法解码: %w", err)
	}
	return dst, nil
}

// Ready 探测受控内部服务的 /health/ready 接口是否返回 200 OK。
func (c *Client) Ready(ctx context.Context) error {
	req, err := c.BuildRequest(ctx, http.MethodGet, []string{"health", "ready"}, nil, nil)
	if err != nil {
		return err
	}
	resp, err := c.Send(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("内部服务未就绪，HTTP %d", resp.StatusCode)
	}
	return nil
}
