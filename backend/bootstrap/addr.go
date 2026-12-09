// Package bootstrap 负责装配 Central（公开 + 内网双端口 Laravel Go 应用）与 Gateway（gnet + Laravel Go 内网应用）的运行期依赖与生命周期。
package bootstrap

import (
	"fmt"
	"net"
	"strings"
)

// NormalizeListenAddr 接受完整 host:port 或 `:port` 形式（如 ":8080" -> "0.0.0.0:8080"），并校验地址合法性。
func NormalizeListenAddr(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("监听地址不能为空")
	}
	if strings.HasPrefix(trimmed, ":") {
		trimmed = "0.0.0.0" + trimmed
	}
	if _, _, err := net.SplitHostPort(trimmed); err != nil {
		return "", fmt.Errorf("监听地址 %q 格式无效: %w", raw, err)
	}
	return trimmed, nil
}
