// Package paging 提供统一的分页参数解析与 LIKE 安全转义。
package paging

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
)

// Page 表示已校验范围的页码与每页条数。
type Page struct {
	Number uint32
	Size   uint32
}

// Offset 返回 SQL OFFSET 值。
func (p Page) Offset() uint32 {
	if p.Number == 0 {
		return 0
	}
	return (p.Number - 1) * p.Size
}

// QueryFirst 按原始查询串解析首个同名参数值，保持与 url.ParseQuery 一致的首值优先语义。
func QueryFirst(rawQuery, field string) (string, bool) {
	vals := QueryAll(rawQuery, field)
	if len(vals) == 0 {
		return "", false
	}
	return vals[0], true
}

// QueryAll 按原始查询串收集指定参数名的全部出现值，供严格单值参数校验。
func QueryAll(rawQuery, field string) []string {
	if rawQuery == "" {
		return nil
	}
	var out []string
	for _, pair := range strings.Split(rawQuery, "&") {
		if pair == "" {
			continue
		}
		k, v, hasEq := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(k)
		if err != nil || key != field {
			continue
		}
		if !hasEq {
			out = append(out, "")
			continue
		}
		val, err := url.QueryUnescape(v)
		if err != nil {
			continue
		}
		out = append(out, val)
	}
	return out
}

// Read 解析默认上限为 100000 页的分页参数。
func Read(rawQuery string, defaultSize uint32) (Page, error) {
	return ReadLimit(rawQuery, defaultSize, 100_000)
}

// ReadLimit 解析并校验 page（1..=maxPage）与 page_size（1..=100）。
func ReadLimit(rawQuery string, defaultSize, maxPage uint32) (Page, error) {
	number, ok := parseUint(rawQuery, "page", 1, maxPage)
	if !ok {
		return Page{}, errors.New("分页参数无效")
	}
	size, ok := parseUint(rawQuery, "page_size", defaultSize, 100)
	if !ok {
		return Page{}, errors.New("分页参数无效：page_size 为 1–100")
	}
	return Page{Number: number, Size: size}, nil
}

func parseUint(rawQuery, field string, defVal, maxVal uint32) (uint32, bool) {
	val, present := QueryFirst(rawQuery, field)
	if !present || val == "" {
		return defVal, true
	}
	parsed, err := strconv.ParseUint(val, 10, 32)
	if err != nil {
		return 0, false
	}
	num := uint32(parsed)
	if num < 1 || num > maxVal {
		return 0, false
	}
	return num, true
}

// LikePattern 转义 MySQL LIKE 通配符并包裹为前后模糊匹配串，查询须配合 `ESCAPE '!'`。
func LikePattern(keyword string) string {
	escaped := strings.ReplaceAll(keyword, "!", "!!")
	escaped = strings.ReplaceAll(escaped, "%", "!%")
	escaped = strings.ReplaceAll(escaped, "_", "!_")
	return "%" + escaped + "%"
}
