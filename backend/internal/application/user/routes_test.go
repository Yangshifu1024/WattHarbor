package user

import (
	"strings"
	"testing"

	"wattharbor/internal/identity"
	"wattharbor/internal/payment"
	"wattharbor/internal/platform/config"
)

// TestUserAssemblyAPINamespace 确认模拟模式下只注册用户侧 API 路由。
func TestUserAssemblyAPINamespace(t *testing.T) {
	router := newRouter(config.User{LoginMode: "development", PaymentMode: "simulation"}, &resources{}, nil, identity.MiniProgram{}, payment.PaymentChannel{Prepay: payment.Simulator{}}, nil)
	for _, route := range router.Routes() {
		if strings.HasPrefix(route.Path, "/api/v1/") && !strings.HasPrefix(route.Path, "/api/v1/user/") {
			t.Fatalf("user mounted another process's route: %s", route.Path)
		}
	}
}
