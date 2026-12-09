package httpx

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"strconv"

	"go.laravel.com/db"
	"go.laravel.com/rate"
	"go.laravel.com/web"
)

// CodedError 描述携带对外 HTTP 状态码、业务码与可选响应载荷的业务或校验错误。
type CodedError interface {
	error
	HTTPStatus() int
	BizCode() uint16
	PublicMessage() string
}

// APIError 实现 CodedError，用于通过 web.Fail(err) 输出保持既有契约的统一信封。
type APIError struct {
	Status  int
	Code    uint16
	Message string
	Data    any
	Fields  []FieldError
	Headers http.Header
	Err     error
}

// Error 返回面向日志或调用方的错误描述。
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil && e.Message == "" {
		return e.Err.Error()
	}
	if e.Message != "" {
		return e.Message
	}
	return http.StatusText(e.Status)
}

// Unwrap 返回底层原因错误以便 errors.Is/As 检查及 5xx 故障上报。
func (e *APIError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// StatusCode 兼容 web.StatusOf 约定，使 Laravel 内核识别该错误对应的 HTTP 状态码。
func (e *APIError) StatusCode() int {
	if e == nil || e.Status < 400 || e.Status >= 600 {
		return http.StatusInternalServerError
	}
	return e.Status
}

// HTTPStatus 返回预期 HTTP 状态码。
func (e *APIError) HTTPStatus() int {
	return e.StatusCode()
}

// BizCode 返回统一 JSON 信封中的业务状态码。
func (e *APIError) BizCode() uint16 {
	return e.Code
}

// PublicMessage 返回对客户端展示的简要提示文本。
func (e *APIError) PublicMessage() string {
	return cmp.Or(e.Message, http.StatusText(e.StatusCode()))
}

// Header 返回附加响应头（如 Retry-After），供 Laravel 错误内核透传。
func (e *APIError) Header() http.Header {
	if e == nil {
		return nil
	}
	return e.Headers
}

// NewError 构造不带底层异常的确定性业务错误，供 handler 通过 web.Fail 返回。
func NewError(status int, code uint16, message string) *APIError {
	return &APIError{
		Status:  status,
		Code:    code,
		Message: message,
	}
}

// NewErrorWithData 构造附带特定 data 载荷的业务错误（如余额不足明细或部分处理计数）。
func NewErrorWithData(status int, code uint16, message string, data any) *APIError {
	return &APIError{
		Status:  status,
		Code:    code,
		Message: message,
		Data:    data,
	}
}

// WrapError 包装底层故障错误以指定对外 HTTP 状态与业务码，同时保留原始 Err 供日志上报。
func WrapError(status int, code uint16, message string, err error) *APIError {
	return &APIError{
		Status:  status,
		Code:    code,
		Message: message,
		Err:     err,
	}
}

// LaravelErrorHandler 返回将框架异常（404/405/422/429/5xx）与业务 CodedError
// 统一映射为 WattHarbor Envelope JSON 格式的 web.Errors 处理器。
func LaravelErrorHandler() web.Errors {
	return web.Errors{
		Report: func(ctx context.Context, err error) {
			slog.ErrorContext(ctx, "HTTP 请求处理故障", "error", err)
		},
		Render: func(r *web.Request, err error) *web.Response {
			reqID := requestIDForError(r)

			if apiErr, ok := errors.AsType[*APIError](err); ok {
				res := WebRespond(reqID, apiErr.StatusCode(), apiErr.BizCode(), apiErr.PublicMessage(), apiErr.Data, apiErr.Fields...)
				if len(apiErr.Headers) > 0 {
					maps.Copy(res.Header, apiErr.Headers)
				}
				return res
			}
			if coded, ok := errors.AsType[CodedError](err); ok {
				return WebRespond(reqID, coded.HTTPStatus(), coded.BizCode(), coded.PublicMessage(), nil)
			}
			if tooMany, ok := errors.AsType[*rate.TooManyAttemptsError](err); ok {
				retrySec := max(int(math.Ceil(tooMany.RetryAfter.Seconds())), 1)
				return WebRespond(reqID, http.StatusTooManyRequests, 4291, "请求过于频繁，请稍后重试", nil).
					WithHeader("Retry-After", strconv.Itoa(retrySec))
			}
			if invalid, ok := errors.AsType[*web.InputError](err); ok {
				fieldErrs := make([]FieldError, 0, len(invalid.Fields))
				for _, f := range invalid.Fields {
					ruleName := "invalid"
					if len(f.Messages) > 0 {
						ruleName = f.Messages[0]
					}
					fieldErrs = append(fieldErrs, FieldError{Field: f.Field, Rule: ruleName})
				}
				return WebRespond(reqID, http.StatusBadRequest, 1005, invalid.Error(), nil, fieldErrs...)
			}
			if errors.Is(err, sql.ErrNoRows) || db.IsNotFound(err) {
				return WebRespond(reqID, http.StatusNotFound, 1004, "记录不存在或已删除", nil)
			}
			if webErr, ok := errors.AsType[*web.Error](err); ok {
				switch webErr.Status {
				case http.StatusNotFound:
					return WebRespond(reqID, http.StatusNotFound, 1004, cmp.Or(webErr.Message, "接口尚未提供，请确认服务版本"), nil)
				case http.StatusMethodNotAllowed:
					return WebRespond(reqID, http.StatusMethodNotAllowed, 1006, "请求方法不支持", nil)
				case http.StatusRequestEntityTooLarge:
					return WebRespond(reqID, http.StatusRequestEntityTooLarge, 1005, "请求体过大", nil)
				case http.StatusBadRequest:
					return WebRespond(reqID, http.StatusBadRequest, 1005, cmp.Or(webErr.Message, "请求参数无效"), nil)
				case http.StatusUnauthorized:
					return WebRespond(reqID, http.StatusUnauthorized, 1001, cmp.Or(webErr.Message, "未登录或登录已失效"), nil)
				case http.StatusForbidden:
					return WebRespond(reqID, http.StatusForbidden, 1003, cmp.Or(webErr.Message, "没有操作权限"), nil)
				case http.StatusConflict:
					return WebRespond(reqID, http.StatusConflict, 2009, cmp.Or(webErr.Message, "业务状态冲突"), nil)
				}
			}
			if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
				_ = tooLarge
				return WebRespond(reqID, http.StatusRequestEntityTooLarge, 1005, "请求体过大", nil)
			}

			status := web.StatusOf(err)
			if status >= 500 {
				return WebRespond(reqID, status, 5003, "服务暂不可用，请稍后重试", nil)
			}
			return WebRespond(reqID, status, 1005, "请求参数无效", nil)
		},
		Respond: func(r *web.Request, res *web.Response, _ error) *web.Response {
			reqID := requestIDForError(r)
			return res.
				WithHeader("Cache-Control", "no-store").
				WithHeader("X-Request-Id", reqID)
		},
	}
}

func requestIDForError(r *web.Request) string {
	if r == nil {
		return ResolveRequestID("")
	}
	if id := RequestIDFromContext(r.Context()); id != "" {
		return id
	}
	return ResolveRequestID(r.Header.Get("X-Request-Id"))
}
