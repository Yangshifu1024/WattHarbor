// Package httpapi 提供公开与受控内网 HTTP 共用的请求编号、统一 JSON 信封与服务令牌校验。
package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"go.laravel.com/web"
)

type requestIDContextKey struct{}

// FieldError 描述未通过输入校验的字段名及客户端可识别的规则标识。
type FieldError struct {
	// Field 为触发校验失败的请求字段路径。
	Field string `json:"field"`
	// Rule 为对应的校验规则编码。
	Rule string `json:"rule"`
}

// Envelope 定义公开与内部接口统一的 JSON 响应信封。
type Envelope struct {
	// Code 为业务状态码，成功固定为 0。
	Code uint16 `json:"code"`
	// Message 为面向调用方的简要状态或错误提示。
	Message string `json:"message"`
	// Data 为业务响应载荷；无数据时序列化为 null。
	Data any `json:"data"`
	// RequestID 与 TraceID 均绑定外层中间件确认的请求编号。
	RequestID string `json:"request_id"`
	// TraceID 与 RequestID 保持同源，兼容历史追踪字段。
	TraceID string `json:"trace_id"`
	// Errors 仅在字段级校验失败时输出。
	Errors []FieldError `json:"errors,omitempty"`
}

// ResolveRequestID 校验入站请求头中的请求编号；合法则原样复用，否则生成 128 位十六进制随机串。
func ResolveRequestID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if isValidRequestID(trimmed) {
		return trimmed
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "00000000000000000000000000000000"
	}
	return hex.EncodeToString(buf[:])
}

func isValidRequestID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// WithRequestID 将已确认的请求编号写入 context。
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDContextKey{}, id)
}

// RequestIDFromContext 从 context 读取请求编号；缺失时返回空串。
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDContextKey{}).(string)
	return id
}

// TokenDigest 计算服务令牌的 SHA-256 摘要，用于恒定时间比对，避免在内存中长期裸传令牌参与分支判断。
func TokenDigest(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

// RequestIDMiddleware 为标准 net/http 服务注入请求编号并回写响应头 X-Request-Id。
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := ResolveRequestID(r.Header.Get("X-Request-Id"))
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(WithRequestID(r.Context(), id)))
	})
}

// ServiceTokenMiddleware 为标准 net/http 路由校验 X-Service-Token，未通过时返回 401/1001。
// 凭据本身及比对细节绝不记录日志。
func ServiceTokenMiddleware(expected [32]byte) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actual := sha256.Sum256([]byte(r.Header.Get("X-Service-Token")))
			if subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
				Respond(w, RequestIDFromContext(r.Context()), http.StatusUnauthorized, 1001, "service token invalid", nil)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// LaravelRequestIDMiddleware 为 Laravel Go 路由提供同契约的请求编号注入与响应头回写中间件。
type LaravelRequestIDMiddleware struct{}

// Handle 解析或生成请求编号，写入 *http.Request 上下文并附加响应头 X-Request-Id。
func (LaravelRequestIDMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	id := ResolveRequestID(r.Header.Get("X-Request-Id"))
	req := r.WithContext(WithRequestID(r.Context(), id))
	res := next(req)
	if res == nil {
		res = web.NoContent()
	}
	return res.WithHeader("X-Request-Id", id)
}

// LaravelMethodNotAllowedMiddleware 将框架默认 405 响应归一化为统一 JSON 信封。
type LaravelMethodNotAllowedMiddleware struct{}

// Handle 在下游返回 405 状态码时输出 405/1006 统一信封。
func (LaravelMethodNotAllowedMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	res := next(r)
	if res != nil && res.Status == http.StatusMethodNotAllowed {
		id := RequestIDFromContext(r.Context())
		if id == "" {
			id = ResolveRequestID(r.Header.Get("X-Request-Id"))
		}
		return WebRespond(id, http.StatusMethodNotAllowed, 1006, "请求方法不支持", nil)
	}
	return res
}

// LaravelServiceTokenMiddleware 为 Laravel Go 内网路由提供恒定时间服务令牌鉴权中间件。
type LaravelServiceTokenMiddleware struct {
	// Expected 为预期 SERVICE_TOKEN 的 SHA-256 摘要。
	Expected [32]byte
}

// Handle 校验请求头 X-Service-Token；校验失败直接拦截并返回 401/1001 统一信封。
func (m LaravelServiceTokenMiddleware) Handle(r *web.Request, next web.Next) *web.Response {
	actual := sha256.Sum256([]byte(r.Header.Get("X-Service-Token")))
	if subtle.ConstantTimeCompare(m.Expected[:], actual[:]) != 1 {
		id := RequestIDFromContext(r.Context())
		if id == "" {
			id = ResolveRequestID(r.Header.Get("X-Request-Id"))
		}
		return WebRespond(id, http.StatusUnauthorized, 1001, "service token invalid", nil)
	}
	return next(r)
}

// Respond 向标准 http.ResponseWriter 输出统一 JSON 信封并设置 Cache-Control: no-store。
func Respond(w http.ResponseWriter, requestID string, status int, code uint16, message string, data any, fieldErrors ...FieldError) {
	if requestID == "" {
		requestID = ResolveRequestID("")
	}
	body := Envelope{
		Code:      code,
		Message:   message,
		Data:      data,
		RequestID: requestID,
		TraceID:   requestID,
		Errors:    fieldErrors,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		http.Error(w, "internal encoding error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Request-Id", requestID)
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

// BadRequest 输出 HTTP 400 / 业务码 1005 与可选的逐字段错误列表。
func BadRequest(w http.ResponseWriter, requestID, message string, fieldErrors ...FieldError) {
	Respond(w, requestID, http.StatusBadRequest, 1005, message, nil, fieldErrors...)
}

// WebRespond 返回适配 Laravel Go 的 *web.Response，统一附加 Cache-Control: no-store 与 X-Request-Id。
func WebRespond(requestID string, status int, code uint16, message string, data any, fieldErrors ...FieldError) *web.Response {
	if requestID == "" {
		requestID = ResolveRequestID("")
	}
	body := Envelope{
		Code:      code,
		Message:   message,
		Data:      data,
		RequestID: requestID,
		TraceID:   requestID,
		Errors:    fieldErrors,
	}
	return web.JSON(body).
		WithStatus(status).
		WithHeader("Cache-Control", "no-store").
		WithHeader("X-Request-Id", requestID)
}

// WebBadRequest 返回适配 Laravel Go 的 400/1005 字段级校验失败响应。
func WebBadRequest(requestID, message string, fieldErrors ...FieldError) *web.Response {
	return WebRespond(requestID, http.StatusBadRequest, 1005, message, nil, fieldErrors...)
}
