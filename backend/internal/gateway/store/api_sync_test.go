package store

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

func TestStartCommandSelectColumnOrder(t *testing.T) {
	memDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开内存数据库失败: %v", err)
	}
	defer func() { _ = memDB.Close() }()

	_, text, args, err := builderSQL(context.Background(), memDB, startCommandSelect())
	if err != nil {
		t.Fatalf("构建 SQL 失败: %v", err)
	}
	if len(args) != 0 {
		t.Fatalf("期望无绑定参数，实际 %v", args)
	}
	want := "select `c`.`command_id`, `c`.`stop_command_id`, `c`.`charge_order_id`, `c`.`order_no`, `c`.`device_id`, `c`.`port_no`, `c`.`port_id`, CAST(c.status AS CHAR) AS status, `c`.`result_code`, `c`.`ack_at` from `charge_command` as `c`"
	if text != want {
		t.Fatalf("投影列顺序与 scanStartCommand 位置扫描不匹配:\nwant: %s\ngot:  %s", want, text)
	}
}
