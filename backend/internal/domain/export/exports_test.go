package export

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"
	"go.laravel.com/db"
	_ "modernc.org/sqlite"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/platform/mysql"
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
		rows := [][]string{{"=站点A", "北京市", "active", "9007199254740993"}}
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
			if string(raw) != "名称,地址,状态,记录 ID\n'=站点A,北京市,active,9007199254740993\n" {
				t.Fatalf("CSV 列名或内容不符: %s", raw)
			}
			// 验证篡改内容会触发 SHA256 校验失败。
			_ = os.WriteFile(path, []byte("tampered"), 0o600)
			if _, err := OpenVerified(context.Background(), dir, task, res, ds, nil); !errors.Is(err, ErrInvalidArtifact) {
				t.Fatalf("篡改文件后期望 ErrInvalidArtifact，实际 %v", err)
			}
		} else {
			book, err := excelize.OpenFile(path)
			if err != nil {
				t.Fatal(err)
			}
			sheet := book.GetSheetName(0)
			header, headerErr := book.GetCellValue(sheet, "D1")
			value, valueErr := book.GetCellValue(sheet, "D2")
			_ = book.Close()
			if headerErr != nil || valueErr != nil || header != "记录 ID" || value != "9007199254740993" {
				t.Fatalf("XLSX 记录 ID 列错误: %q %q (%v, %v)", header, value, headerErr, valueErr)
			}
		}
		_ = RemoveArtifacts(dir, task)
		if _, err := os.Stat(filepath.Join(tmpDir, "v1", task.TaskNo+"."+fmtName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("RemoveArtifacts 后文件仍存在")
		}
	}

	// 验证账单 31 天时间区间校验。
	from, to, ok := ParseBillPeriod(map[string]any{"from": "2026-01-01", "to": "2026-01-31"})
	if !ok || from.Format(time.RFC3339) != "2025-12-31T16:00:00Z" || to.Format(time.RFC3339) != "2026-01-31T16:00:00Z" {
		t.Fatalf("31 天闭区间应按北京时间零点换算，实际 %v 至 %v，合法=%t", from, to, ok)
	}
	if _, _, ok := ParseBillPeriod(map[string]any{"from": "2026-01-01", "to": "2026-02-01"}); ok {
		t.Fatal("32 天区间应拒绝")
	}
	_ = json.Valid
}

func TestScopedArtifactsRequireVendorCoverage(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if _, err := sqlDB.Exec(`CREATE TABLE admin_data_scope (admin_user_id INTEGER, scope_type TEXT, scope_id INTEGER);
		INSERT INTO admin_data_scope VALUES (1,'vendor',11), (2,'vendor',12),
		(3,'vendor',11), (3,'station',21), (4,'vendor',12), (4,'station',21)`); err != nil {
		t.Fatal(err)
	}
	connection, err := mysql.WrapLaravelDB(sqlDB, db.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	ctx := mysql.AttachContext(context.Background(), connection)
	read := func(actor uint64) scope.DataScope {
		t.Helper()
		ds, err := scope.ReadCtx(ctx, actor)
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	for _, resource := range []string{"orders", "stations"} {
		res, _ := FindResource(resource)
		for _, tc := range []struct {
			name             string
			owner, requester uint64
			wantAllowed      bool
		}{
			{name: "保留原厂商", owner: 1, requester: 1, wantAllowed: true},
			{name: "不同厂商不能覆盖", owner: 1, requester: 2},
			{name: "相同站点不能覆盖不同厂商", owner: 3, requester: 4},
			{name: "厂商限定拒绝历史全局导出", owner: 5, requester: 1},
			{name: "全局管理员可覆盖受限范围", owner: 1, requester: 5, wantAllowed: true},
		} {
			t.Run(resource+"/"+tc.name, func(t *testing.T) {
				dir := NewDirectory(t.TempDir())
				task := &Task{TaskNo: "EXP5757", Resource: resource, FileFormat: "csv", RequestedBy: tc.owner, RowCount: 1}
				rows := [][]string{make([]string, len(res.Columns))}
				rows[0][0] = "测试导出"
				doc, err := NewDocument(task, res, read(tc.owner), nil, rows)
				if err != nil {
					t.Fatal(err)
				}
				filePath, err := doc.Write(ctx, dir)
				if err != nil {
					t.Fatal(err)
				}
				task.FilePath = &filePath
				opened, err := OpenVerified(ctx, dir, task, res, read(tc.requester), nil)
				if opened != nil {
					_ = opened.File.Close()
				}
				if tc.wantAllowed {
					if err != nil || opened == nil {
						t.Fatalf("范围覆盖应允许下载: %v", err)
					}
					return
				}
				var denied *ForbiddenError
				if !errors.As(err, &denied) {
					t.Fatalf("厂商范围不足必须拒绝下载: %v", err)
				}
			})
		}
	}
}

func TestExportIDRange(t *testing.T) {
	lo, hi, err := ParseIDRange(map[string]any{"min_id": "9007199254740993", "max_id": "18446744073709551615"})
	if err != nil || lo != 9007199254740993 || hi != ^uint64(0) {
		t.Fatal(lo, hi, err)
	}
	for _, invalid := range []map[string]any{{"unknown": "1"}, {"min_id": 3}, {"max_id": "0"}, {"min_id": "4", "max_id": "3"}} {
		if _, _, err := ParseIDRange(invalid); err == nil {
			t.Errorf("接受无效区间 %v", invalid)
		}
	}
}

func TestSplitLargeStationExport(t *testing.T) {
	pool, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	_, err = pool.Exec(`CREATE TABLE station(id INTEGER PRIMARY KEY, name TEXT,address TEXT,status TEXT,deleted_at TEXT);
 INSERT INTO station(id,name,status) WITH RECURSIVE seq(id) AS
 (VALUES(1) UNION ALL SELECT id+1 FROM seq WHERE id<50001) SELECT id,'测试站点','active' FROM seq`)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := mysql.WrapLaravelDB(pool, db.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	ctx := mysql.AttachContext(context.Background(), conn)
	res, _ := FindResource("stations")
	for _, tc := range []struct {
		filter      map[string]any
		count       int
		first, last string
	}{
		{nil, MaxRows + 1, "1", "50001"},
		{map[string]any{"max_id": "50000"}, MaxRows, "1", "50000"},
		{map[string]any{"min_id": "50001"}, 1, "50001", "50001"},
	} {
		rows, err := QueryRecordsCtx(ctx, res, scope.DataScope{Unrestricted: true}, tc.filter, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != tc.count || rows[0][0] != "测试站点" || rows[0][3] != tc.first || rows[len(rows)-1][3] != tc.last {
			t.Fatalf("区间 %v 返回 %d 行", tc.filter, len(rows))
		}
	}
}
