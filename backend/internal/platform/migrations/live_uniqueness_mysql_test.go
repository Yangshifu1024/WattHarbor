package migrations

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"

	"wattharbor/internal/platform/mysql"
)

func TestLiveUserAndPortUniquenessMySQL(t *testing.T) {
	dsn := os.Getenv("TEST_MYSQL_URL")
	if dsn == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过用户与端口唯一约束测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool, err := mysql.Connect(ctx, dsn, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pool.Close() }()

	for _, tc := range []struct {
		table, insert, remove, count string
		oldKey, newKey               string
	}{
		{
			table: "user", insert: "INSERT INTO `user` (openid,phone) VALUES (?, '19900000082')",
			remove: "UPDATE `user` SET deleted_at=UTC_TIMESTAMP(3) WHERE openid=?",
			count:  "SELECT COUNT(*) FROM `user` WHERE phone='19900000082'",
			oldKey: "test-82-openid-old", newKey: "test-82-openid-new",
		},
		{
			table: "device_port", insert: "INSERT INTO device_port (port_code,device_id,port_no) VALUES (?, 'test-82-device', 6)",
			remove: "UPDATE device_port SET deleted_at=UTC_TIMESTAMP(3) WHERE port_code=?",
			count:  "SELECT COUNT(*) FROM device_port WHERE device_id='test-82-device' AND port_no=6",
			oldKey: "test-82-port-old", newKey: "test-82-port-new",
		},
	} {
		t.Run(tc.table, func(t *testing.T) {
			tx, err := pool.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, tc.insert, tc.oldKey); err != nil {
				t.Fatal(err)
			}
			_, err = tx.ExecContext(ctx, tc.insert, tc.newKey)
			var duplicate *driver.MySQLError
			if !errors.As(err, &duplicate) || duplicate.Number != 1062 {
				t.Fatalf("活跃记录的键必须唯一，实际 %v", err)
			}
			if _, err := tx.ExecContext(ctx, tc.remove, tc.oldKey); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, tc.insert, tc.newKey); err != nil {
				t.Fatalf("软删除后应能重用该键: %v", err)
			}
			var count int
			if err := tx.QueryRowContext(ctx, tc.count).Scan(&count); err != nil || count != 2 {
				t.Fatalf("新行和软删行应共存，实际 %d，错误 %v", count, err)
			}
		})
	}
}
