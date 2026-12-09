package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"go.laravel.com/validation"
	"go.laravel.com/web"
)

// ValidateStrict 按严格契约（有界体、单一 JSON 对象、拒绝未知字段）解码请求体；
// 若目标类型实现 validation.Rules 规则方法，则自动执行声明式规则校验。
func ValidateStrict[T any](r *web.Request, limit int64, allowEmptyNull bool) (T, error) {
	var zero T
	raw, err := ReadBoundedBody(r, limit)
	if err != nil {
		return zero, NewError(http.StatusBadRequest, 1005, "请求内容无效或包含未知字段")
	}
	trimmed := bytes.TrimSpace(raw)
	if allowEmptyNull && bytes.Equal(trimmed, []byte("null")) {
		return zero, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&zero); err != nil {
		return zero, NewError(http.StatusBadRequest, 1005, "请求内容无效或包含未知字段")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return zero, NewError(http.StatusBadRequest, 1005, "请求只能包含一个 JSON 对象")
	}
	if errs, err := validation.Validate(r.Context(), &zero); err != nil {
		return zero, err
	} else if len(errs) > 0 {
		return zero, &web.InputError{Fields: errs}
	}
	return zero, nil
}

// Validate 使用 go.laravel.com/web 规则校验或宽松解码目标结构体，
// 失败时统一映射为兼容 HTTP 400 / 1005 的参数错误。
func Validate[T any](r *web.Request, limit int64) (T, error) {
	var zero T
	raw, err := ReadBoundedBody(r, limit)
	if err != nil {
		return zero, NewError(http.StatusBadRequest, 1005, "请求参数无效")
	}
	if err := json.Unmarshal(raw, &zero); err != nil {
		return zero, NewError(http.StatusBadRequest, 1005, "请求参数无效")
	}
	if errs, err := validation.Validate(r.Context(), &zero); err != nil {
		return zero, err
	} else if len(errs) > 0 {
		return zero, &web.InputError{Fields: errs}
	}
	return zero, nil
}
