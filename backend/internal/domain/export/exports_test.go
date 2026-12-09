package export

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wattharbor/internal/domain/identity/scope"
)

func TestCSVAndXLSXWriteVerifyAndFormulaEscape(t *testing.T) {
	if got := SafeCell("=CMD()"); got != "'=CMD()" {
		t.Fatalf("公式注入前缀应转义，实际 %q", got)
	}
	if got := SafeCell("-123.45"); got != "-123.45" {
		t.Fatalf("合法负数不应被额外加引号，实际 %q", got)
	}

	tmpDir := t.TempDir()
	dir := NewDirectory(tmpDir)
	res, ok := FindResource("stations")
	if !ok {
		t.Fatal("未找到 stations 导出资源")
	}
	ds := scope.DataScope{Unrestricted: true}
	future := time.Now().UTC().Add(time.Hour)

	for _, fmtName := range []string{"csv", "xlsx"} {
		task := &Task{
			TaskNo:      "EXP0123456789ABCDEF0123456789ABCDEF",
			Resource:    "stations",
			FileFormat:  fmtName,
			Status:      "completed",
			RequestedBy: 1,
			RowCount:    1,
			ExpiresAt:   &future,
		}
		rows := [][]string{{"=站点A", "北京市", "active"}}
		doc, err := NewDocument(task, res, ds, nil, rows)
		if err != nil {
			t.Fatalf("NewDocument(%s) 失败: %v", fmtName, err)
		}
		path, err := doc.Write(context.Background(), dir)
		if err != nil {
			t.Fatalf("Document.Write(%s) 失败: %v", fmtName, err)
		}
		task.FilePath = &path

		opened, err := OpenVerified(context.Background(), dir, task, res, ds, nil)
		if err != nil {
			t.Fatalf("OpenVerified(%s) 失败: %v", fmtName, err)
		}
		_ = opened.File.Close()

		// 校验脱敏规则变化会拒绝下载旧导出。
		if _, err := OpenVerified(context.Background(), dir, task, res, ds, []string{"address"}); err == nil {
			t.Fatalf("脱敏规则新增后(%s)应拒绝下载", fmtName)
		} else {
			var fErr *ForbiddenError
			if !errors.As(err, &fErr) {
				t.Fatalf("期望 ForbiddenError，实际 %T: %v", err, err)
			}
		}

		if fmtName == "csv" {
			raw, _ := os.ReadFile(path)
			if !strings.Contains(string(raw), "'=站点A") {
				t.Fatalf("CSV 内容缺少公式转义: %s", string(raw))
			}
			// 验证篡改内容会触发 SHA256 校验失败。
			_ = os.WriteFile(path, []byte("tampered"), 0o600)
			if _, err := OpenVerified(context.Background(), dir, task, res, ds, nil); !errors.Is(err, ErrInvalidArtifact) {
				t.Fatalf("篡改文件后期望 ErrInvalidArtifact，实际 %v", err)
			}
		}
		_ = RemoveArtifacts(dir, task)
		if _, err := os.Stat(filepath.Join(tmpDir, "v1", task.TaskNo+"."+fmtName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("RemoveArtifacts 后文件仍存在")
		}
	}

	// 验证账单 31 天时间区间校验。
	if _, _, ok := ParseBillPeriod(map[string]any{"from": "2026-01-01", "to": "2026-01-31"}); !ok {
		t.Fatal("31 天闭区间应合法")
	}
	if _, _, ok := ParseBillPeriod(map[string]any{"from": "2026-01-01", "to": "2026-02-01"}); ok {
		t.Fatal("32 天区间应拒绝")
	}
	_ = json.Valid
}
