package snowflake

import "testing"

func TestAdvanceClockRollbackAndRollover(t *testing.T) {
	if m, s, err := advance(101, 5, 100); err != nil || m != 101 || s != 6 {
		t.Fatalf("时钟回拨期望 (101, 6, nil)，实际 (%d, %d, %v)", m, s, err)
	}
	if m, s, err := advance(101, 4095, 101); err != nil || m != 102 || s != 0 {
		t.Fatalf("序列溢出期望 (102, 0, nil)，实际 (%d, %d, %v)", m, s, err)
	}
	if m, s, err := advance(100, 100, 101); err != nil || m != 101 || s != 0 {
		t.Fatalf("时间推进期望 (101, 0, nil)，实际 (%d, %d, %v)", m, s, err)
	}
	if _, _, err := advance((1<<41)-1, 4095, 101); err == nil {
		t.Fatal("毫秒上界溢出必须返回错误")
	}
}
