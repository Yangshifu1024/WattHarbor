// Package wechat 封装微信小程序登录（jscode2session）与手机号授权（stable_token + getuserphonenumber），
// 并支持开发模式下以 `dev:<account>` 免外呼渠道快速登录。
package wechat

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
	"sync"
	"time"
)

// LoginMode 区分生产微信渠道与本地开发模式。
type LoginMode string

const (
	LoginModeWechat      LoginMode = "wechat"
	LoginModeDevelopment LoginMode = "development"
)

// Identity 表示微信或开发登录解析得到的唯一用户身份。
type Identity struct {
	OpenID  string
	UnionID string
}

type cachedAccessToken struct {
	token        string
	refreshAfter time.Time
}

// LoginChannel 提供用户登录凭据交换与微信手机号解码能力。
type LoginChannel struct {
	mode       LoginMode
	httpClient *http.Client
	origin     string
	appID      string
	secret     string

	mu     sync.Mutex
	access *cachedAccessToken
}

// NewLoginChannel 根据运行模式构建登录渠道客户端；wechat 模式强校验 APPID 与 SECRET。
func NewLoginChannel(mode LoginMode, appID, secret string) (*LoginChannel, error) {
	if mode == LoginModeDevelopment {
		return &LoginChannel{mode: LoginModeDevelopment}, nil
	}
	if mode != LoginModeWechat {
		return nil, fmt.Errorf("未知微信登录模式: %s", mode)
	}
	if strings.TrimSpace(appID) == "" {
		return nil, errors.New("缺少 WECHAT_APPID")
	}
	if strings.TrimSpace(secret) == "" {
		return nil, errors.New("缺少 WECHAT_SECRET")
	}
	return &LoginChannel{
		mode:   LoginModeWechat,
		origin: "https://api.weixin.qq.com",
		appID:  appID,
		secret: secret,
		httpClient: &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// IsDevelopment 判断是否处于本地开发登录模式。
func (c *LoginChannel) IsDevelopment() bool {
	return c == nil || c.mode == LoginModeDevelopment
}

// ExchangeLoginCode 将小程序登录 code 换取 OpenID/UnionID。
// 注意：外呼错误会剥离 URL，避免泄露 AppSecret。
func (c *LoginChannel) ExchangeLoginCode(ctx context.Context, code string) (Identity, error) {
	if c.IsDevelopment() {
		account, ok := strings.CutPrefix(code, "dev:")
		if !ok || len(account) < 1 || len(account) > 64 {
			return Identity{}, errors.New("开发登录编号无效")
		}
		for i := 0; i < len(account); i++ {
			b := account[i]
			if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_') {
				return Identity{}, errors.New("开发登录编号无效")
			}
		}
		return Identity{OpenID: "development:" + account}, nil
	}

	u, err := url.Parse(c.origin + "/sns/jscode2session")
	if err != nil {
		return Identity{}, err
	}
	q := u.Query()
	q.Set("appid", c.appID)
	q.Set("secret", c.secret)
	q.Set("js_code", code)
	q.Set("grant_type", "authorization_code")
	u.RawQuery = q.Encode()

	var reply struct {
		OpenID  string `json:"openid"`
		UnionID string `json:"unionid"`
		ErrCode int64  `json:"errcode"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Identity{}, errors.New("构造微信登录请求失败")
	}
	if err := c.doJSON(req, &reply); err != nil {
		return Identity{}, err
	}
	if reply.ErrCode != 0 || reply.OpenID == "" {
		return Identity{}, errors.New("微信未返回用户身份")
	}
	return Identity{OpenID: reply.OpenID, UnionID: reply.UnionID}, nil
}

// ExchangePhone 使用一次性微信手机号授权凭证换取 `purePhoneNumber`。
func (c *LoginChannel) ExchangePhone(ctx context.Context, code string) (string, error) {
	if c.IsDevelopment() {
		return "", errors.New("开发模式不支持微信凭证换取手机号")
	}
	token, err := c.accessToken(ctx)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(c.origin + "/wxa/business/getuserphonenumber")
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("access_token", token)
	u.RawQuery = q.Encode()

	body, _ := json.Marshal(map[string]string{"code": code})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return "", errors.New("构造微信手机号请求失败")
	}
	req.Header.Set("Content-Type", "application/json")

	var reply struct {
		ErrCode   int64 `json:"errcode"`
		PhoneInfo *struct {
			PurePhoneNumber string `json:"purePhoneNumber"`
		} `json:"phone_info"`
	}
	if err := c.doJSON(req, &reply); err != nil {
		return "", err
	}
	if reply.ErrCode == 40001 || reply.ErrCode == 42001 {
		c.mu.Lock()
		if c.access != nil && c.access.token == token {
			c.access = nil
		}
		c.mu.Unlock()
	}
	if reply.ErrCode != 0 || reply.PhoneInfo == nil || reply.PhoneInfo.PurePhoneNumber == "" {
		return "", errors.New("微信拒绝手机号授权")
	}
	return reply.PhoneInfo.PurePhoneNumber, nil
}

func (c *LoginChannel) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	if c.access != nil && c.access.refreshAfter.After(now) {
		return c.access.token, nil
	}

	payload, _ := json.Marshal(map[string]any{
		"appid":         c.appID,
		"secret":        c.secret,
		"grant_type":    "client_credential",
		"force_refresh": false,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+"/cgi-bin/stable_token", bytes.NewReader(payload))
	if err != nil {
		return "", errors.New("构造微信稳定凭据请求失败")
	}
	req.Header.Set("Content-Type", "application/json")

	var reply struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		ErrCode     int64  `json:"errcode"`
	}
	if err := c.doJSON(req, &reply); err != nil {
		return "", err
	}
	if reply.ErrCode != 0 || reply.AccessToken == "" || reply.ExpiresIn <= 0 {
		return "", errors.New("微信未返回有效访问凭据")
	}
	c.access = &cachedAccessToken{
		token:        reply.AccessToken,
		refreshAfter: now.Add(time.Duration(reply.ExpiresIn/2) * time.Second),
	}
	return reply.AccessToken, nil
}

func (c *LoginChannel) doJSON(req *http.Request, dst any) error {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return errors.New("微信渠道请求失败")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("微信渠道返回状态 %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return errors.New("读取微信响应失败")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return errors.New("解析微信响应失败")
	}
	return nil
}
