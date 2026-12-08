package scope

import (
	"reflect"
	"testing"
)

func TestScopeAllowAndRestrictSQL(t *testing.T) {
	full := DataScope{Unrestricted: true}
	if !full.AllowsStation(99) || !full.AllowsVendor(88) {
		t.Fatal("无限制作用域应放行所有站点与厂商")
	}
	sqlFrag, args := full.RestrictStations("s.id")
	if sqlFrag != "" || len(args) != 0 {
		t.Fatalf("无限制作用域不应生成过滤条件: %q %v", sqlFrag, args)
	}

	restricted := DataScope{stations: []uint64{10, 20}, vendors: []uint64{30}}
	sID, vID, otherV := uint64(10), uint64(30), uint64(31)
	if !restricted.AllowsDevice(&sID, &vID) {
		t.Fatal("命中站点和厂商范围应放行")
	}
	if restricted.AllowsDevice(&sID, &otherV) || restricted.AllowsDevice(nil, &vID) {
		t.Fatal("未命中站点或厂商范围应拦截")
	}
	clause, cArgs := restricted.RestrictStations("d.station_id")
	if clause != " AND d.station_id IN (?, ?)" || !reflect.DeepEqual(cArgs, []any{uint64(10), uint64(20)}) {
		t.Fatalf("IN 条件异常: %q %v", clause, cArgs)
	}
}
