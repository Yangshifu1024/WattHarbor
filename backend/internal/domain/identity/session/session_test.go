package session

import (
	"encoding/json"
	"testing"
)

func TestExactIDAndLayoutParse(t *testing.T) {
	type payload struct {
		UID ExactID `json:"uid"`
	}
	raw, err := json.Marshal(payload{UID: ExactID(9007199254740993)})
	if err != nil {
		t.Fatalf("Marshal 失败: %v", err)
	}
	if string(raw) != `{"uid":"9007199254740993"}` {
		t.Fatalf("ExactID 序列化不符合预期: %s", string(raw))
	}
	var decoded payload
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.UID != ExactID(9007199254740993) {
		t.Fatalf("ExactID 字符串反序列化失败: %v %+v", err, decoded)
	}
	if err := json.Unmarshal([]byte(`{"uid":42}`), &decoded); err == nil {
		t.Fatalf("ExactID 不应接受裸整型数字: %+v", decoded)
	}
	decoded.UID = ExactID(99)
	if err := json.Unmarshal([]byte(`{"uid":null}`), &decoded); err != nil || decoded.UID != 0 {
		t.Fatalf("ExactID null 反序列化应为 0: %v %+v", err, decoded)
	}

	layout := Layout{KeyPrefix: "admin:session:", TokenPrefix: "ART_"}
	sid, err := RandomToken(16)
	if err != nil || len(sid) != 22 {
		t.Fatalf("RandomToken(16) 异常: %v len=%d", err, len(sid))
	}
	sec, err := RandomToken(32)
	if err != nil || len(sec) != 43 {
		t.Fatalf("RandomToken(32) 异常: %v len=%d", err, len(sec))
	}
	gotSID, gotSec, err := layout.Parse("ART_" + sid + "." + sec)
	if err != nil || gotSID != sid || gotSec != sec {
		t.Fatalf("Parse 失败: err=%v sid=%q sec=%q", err, gotSID, gotSec)
	}
	if _, _, err := layout.Parse("URT_" + sid + "." + sec); err == nil {
		t.Fatal("错误前缀不应通过 Parse")
	}
}
