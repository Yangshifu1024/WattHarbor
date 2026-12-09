package internalapi

import "testing"

func TestFrozenIdentityIgnoresSegmentsAndPreservesPrecision(t *testing.T) {
	first := `{"charge_order_id":18446744073709551615,"meter":{"energy":0.9812345678901234567,"segments":[1]}}`
	retry := `{"meter":{"segments":[2],"energy":0.9812345678901234567},"charge_order_id":18446744073709551615}`

	if !sameFrozenIdentity(first, retry) {
		t.Fatal("忽略 segments 与键顺序后应判定一致")
	}
	if sameFrozenIdentity(first, `{"meter":{"segments":[2],"energy":0.9812345678901234567},"charge_order_id":18446744073709551614}`) {
		t.Fatal("64 位无符号整数字节级变化不应判为相同")
	}
	if sameFrozenIdentity(first, `{"meter":{"segments":[2],"energy":0.9812345678901234568},"charge_order_id":18446744073709551615}`) {
		t.Fatal("高精度浮点字符串变化不应判为相同")
	}
	if !sameFrozenIdentity("null", " null ") {
		t.Fatal("等价 null 应判定一致")
	}
}
