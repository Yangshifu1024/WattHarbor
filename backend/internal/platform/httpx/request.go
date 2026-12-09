package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"go.laravel.com/web"
)

// DefaultMaxBodyBytes 为未显式指定上限时允许读取的请求体字节数（64 KiB）。
const DefaultMaxBodyBytes int64 = 64 << 10

// RequestID 返回请求编号中间件写入上下文的请求编号；缺失时为空串。
func RequestID(r *web.Request) string {
	return RequestIDFromContext(r.Context())
}

// OK 返回 HTTP 200 / 业务码 0 的统一信封。
func OK(r *web.Request, data any) *web.Response {
	return WebRespond(RequestID(r), http.StatusOK, 0, "ok", data)
}

// Invalid 返回 HTTP 400 / 业务码 1005 的参数错误信封。
func Invalid(r *web.Request, message string) *web.Response {
	return WebRespond(RequestID(r), http.StatusBadRequest, 1005, message, nil)
}

// Error 返回指定 HTTP 状态与业务码、data 为空的错误信封；code 取值须在 uint16 范围内。
func Error(r *web.Request, status, code int, message string) *web.Response {
	return WebRespond(RequestID(r), status, uint16(code), message, nil)
}

// ReadBoundedBody 读取至多 limit 字节请求体（limit<=0 时取 DefaultMaxBodyBytes）；
// 请求体缺失或超限时返回错误，不区分具体原因以免向客户端泄露细节。
func ReadBoundedBody(r *web.Request, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = DefaultMaxBodyBytes
	}
	req := r.Request
	if req == nil || req.Body == nil {
		return nil, errors.New("请求体为空")
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("请求体过大")
	}
	return raw, nil
}

// DecodeJSON 按宽松规则（允许未知字段）解析有界请求体；失败时返回零值与 false。
func DecodeJSON[T any](r *web.Request, limit int64) (T, bool) {
	var zero T
	raw, err := ReadBoundedBody(r, limit)
	if err != nil {
		return zero, false
	}
	if err := json.Unmarshal(raw, &zero); err != nil {
		return zero, false
	}
	return zero, true
}

// PathPositiveUint64 解析纯十进制数字组成的正整数路径参数；空值、含符号、为 0 或溢出时返回 false。
func PathPositiveUint64(r *web.Request, param string) (uint64, bool) {
	raw := r.PathValue(param)
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 {
		return 0, false
	}
	return v, true
}
