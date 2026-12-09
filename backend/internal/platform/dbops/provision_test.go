package dbops

import (
	"context"
	"strings"
	"testing"
)

func TestBuildProvisionStatementsEscapingAndGrants(t *testing.T) {
	stmts, err := BuildProvisionStatements("root-pass", "a'b\\c\nd")
	if err != nil {
		t.Fatalf("BuildProvisionStatements 失败: %v", err)
	}
	if len(stmts) != 5 {
		t.Fatalf("期望 5 条语句，实际 %d", len(stmts))
	}
	if stmts[0] != "SET SESSION sql_mode='NO_BACKSLASH_ESCAPES'" {
		t.Fatalf("首条 sql_mode 语句不匹配: %s", stmts[0])
	}
	if !strings.Contains(stmts[1], "'a''b\\c\nd'") || !strings.Contains(stmts[2], "'a''b\\c\nd'") {
		t.Fatalf("密码单引号、反斜杠或换行未按预期保留: %v", stmts[1:3])
	}
	if stmts[4] != "GRANT SELECT, INSERT, UPDATE, DELETE ON `wattharbor`.* TO 'wattharbor_app'@'%'" {
		t.Fatalf("权限授予语句超出最小范围: %s", stmts[4])
	}
}

func TestBuildProvisionStatementsRejectsMissingOrNULWithoutLeaking(t *testing.T) {
	cases := []struct {
		name string
		root string
		app  string
	}{
		{name: "missing root", root: "", app: "app-secret"},
		{name: "missing app", root: "root-secret", app: ""},
		{name: "nul in root", root: "root\x00secret", app: "app-secret"},
		{name: "nul in app", root: "root-secret", app: "app\x00secret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildProvisionStatements(tc.root, tc.app)
			if err == nil {
				t.Fatal("期望报错但返回 nil")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("错误消息不得泄漏凭据: %s", err.Error())
			}
		})
	}
}

func TestRunProvisionRuntimeValidation(t *testing.T) {
	err := RunProvisionRuntime(context.Background(), ProvisionOptions{
		RootPassword: "",
		AppPassword:  "secret",
	})
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("错误返回异常: %v", err)
	}
}
