// Package weburl 校验用户或后台传入的外部链接，仅放行格式合法的 HTTPS URL。
package weburl

import (
	"net/url"
	"strings"
)

// ValidHTTPS 校验 value 长度不超过 maxLen 且为带主机名、无空白控制字符的 https URL。
func ValidHTTPS(value string, maxLen int) bool {
	if len(value) > maxLen || strings.ContainsFunc(value, func(r rune) bool {
		return r <= ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		return false
	}
	u, err := url.Parse(value)
	if err != nil {
		return false
	}
	return u.Scheme == "https" && u.Host != "" && strings.Contains(value, "://")
}
