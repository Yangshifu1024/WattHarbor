package dc589

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestLocalConfigSpecRoundTripAndValidation(t *testing.T) {
	spec := LocalConfigSpec{
		RunMode:            3,
		Volume:             7,
		LocalCoinQuantity:  360,
		LocalCardQuantity:  180,
		CardDeductDeciYuan: 15,
		CardRefund:         1,
		TierDeciWatts:      [5]uint16{1250, 2255, 3500, 4805, 6500},
		TierRatioPercent:   TierRatios{100, 95, 90, 85, 80},
		StopWhenFull:       1,
		FloatDeciWatts:     125,
		FloatSeconds:       2400,
		RemoveSeconds:      420,
		Password:           4321,
		TemperatureGuard:   75,
	}
	params, err := NewParameters(spec)
	if err != nil {
		t.Fatalf("合法 LocalConfigSpec 编码失败: %v", err)
	}
	if params.LocalSpec() != spec {
		t.Fatalf("LocalSpec 往返不一致: got %+v want %+v", params.LocalSpec(), spec)
	}

	session := [6]byte{1, 2, 3, 4, 5, 6}
	setFrame := SetConfigFrame(session, params)
	if setFrame.Command != CmdSetConfig || setFrame.Session != session || len(setFrame.Data) != 33 {
		t.Fatalf("SetConfigFrame 无效: %+v", setFrame)
	}
	readFrame := ReadConfigFrame(session)
	if readFrame.Command != CmdReadConfig || readFrame.Session != session || len(readFrame.Data) != 1 || readFrame.Data[0] != 0 {
		t.Fatalf("ReadConfigFrame 无效: %+v", readFrame)
	}

	reportFrame, ok := ConfigReport(readFrame, params)
	if !ok {
		t.Fatal("ConfigReport 应成功构造 C6")
	}
	parsed, err := ParseConfigReport(reportFrame)
	if err != nil {
		t.Fatalf("ParseConfigReport 失败: %v", err)
	}
	if parsed.LocalSpec() != spec {
		t.Fatalf("ParseConfigReport 往返不一致: got %+v", parsed.LocalSpec())
	}

	// 42 字节双口八档应明确拒绝。
	if _, err := ParseConfigReport(Frame{Command: CmdConfigReport, Data: make([]byte, 42)}); err == nil {
		t.Fatal("42 字节八档扩展应被 ParseConfigReport 拒绝")
	}
}

func TestLocalConfigSpecRejectionCodes(t *testing.T) {
	mutate := func(fn func(*LocalConfigSpec)) LocalConfigSpec {
		s := DefaultLocalConfigSpec()
		fn(&s)
		return s
	}
	cases := []struct {
		name string
		spec LocalConfigSpec
		code uint8
	}{
		{"mode", mutate(func(s *LocalConfigSpec) { s.RunMode = 5 }), 1},
		{"volume", mutate(func(s *LocalConfigSpec) { s.Volume = 9 }), 2},
		{"coin", mutate(func(s *LocalConfigSpec) { s.LocalCoinQuantity = 1000 }), 3},
		{"card", mutate(func(s *LocalConfigSpec) { s.LocalCardQuantity = 1000 }), 4},
		{"deduct", mutate(func(s *LocalConfigSpec) { s.CardDeductDeciYuan = 251 }), 5},
		{"refund", mutate(func(s *LocalConfigSpec) { s.CardRefund = 2 }), 6},
		{"tier_watts_order", mutate(func(s *LocalConfigSpec) { s.TierDeciWatts[1] = 1000 }), 7},
		{"tier_ratio_first", mutate(func(s *LocalConfigSpec) { s.TierRatioPercent[0] = 90 }), 8},
		{"stop_full", mutate(func(s *LocalConfigSpec) { s.StopWhenFull = 2 }), 9},
		{"float_watts", mutate(func(s *LocalConfigSpec) { s.FloatDeciWatts = 5 }), 10},
		{"float_secs", mutate(func(s *LocalConfigSpec) { s.FloatSeconds = 100 }), 11},
		{"remove_secs", mutate(func(s *LocalConfigSpec) { s.RemoveSeconds = 4 }), 12},
		{"temp_guard", mutate(func(s *LocalConfigSpec) { s.TemperatureGuard = 49 }), 13},
	}
	for _, tc := range cases {
		_, err := NewParameters(tc.spec)
		var rej *ConfigRejectedError
		if !errors.As(err, &rej) || rej.Code != tc.code {
			t.Fatalf("%s 期望 C4 错误码 %d，实际 %v", tc.name, tc.code, err)
		}
		if msg := ConfigRejectionMessage(rej.Code); msg == "" || msg == "成功" {
			t.Fatalf("错误码 %d 应有中文描述，实际 %q", rej.Code, msg)
		}
	}

	ackFrame := ConfigAck([6]byte{9}, 7)
	code, err := ParseConfigAck(ackFrame)
	if err != nil || code != 7 {
		t.Fatalf("ParseConfigAck 失败: code=%d err=%v", code, err)
	}
	if !IsConfigRequest(ConfigRequest()) || IsConfigRequest(Frame{Command: CmdConfigRequest, Data: []byte{1}}) {
		t.Fatal("IsConfigRequest 校验不符合预期")
	}
}

func TestRemovePowerAndRemoteControlFrames(t *testing.T) {
	session := [6]byte{0xaa, 0xbb, 1, 2, 3, 4}
	qFrame := QueryRemovePowerFrame(session)
	reply, changed, err := PowerControlReply(qFrame, 250)
	if err != nil || changed != nil {
		t.Fatalf("查询 E0 应答失败: changed=%v err=%v", changed, err)
	}
	parsedRP, err := ParseRemovePowerReply(reply)
	if err != nil || parsedRP.Failed || parsedRP.ValueDeciWatts != 250 {
		t.Fatalf("ParseRemovePowerReply 查询异常: %+v err=%v", parsedRP, err)
	}

	if _, err := SetRemovePowerFrame(session, PowerControlFailure); err == nil {
		t.Fatal("SetRemovePowerFrame 应拒绝 0xFFF1")
	}
	sFrame, err := SetRemovePowerFrame(session, 185)
	if err != nil {
		t.Fatalf("SetRemovePowerFrame 失败: %v", err)
	}
	reply, changed, err = PowerControlReply(sFrame, 250)
	if err != nil || changed == nil || *changed != 185 {
		t.Fatalf("设置 E0 应答异常: changed=%v err=%v", changed, err)
	}
	parsedRP, err = ParseRemovePowerReply(reply)
	if err != nil || parsedRP.Failed || parsedRP.ValueDeciWatts != 185 {
		t.Fatalf("ParseRemovePowerReply 设置异常: %+v err=%v", parsedRP, err)
	}

	// A2 复位与升级模式
	resetFrame, err := RemoteControlFrame(session, RemoteControlCommand{Action: RemoteControlReset})
	if err != nil || !RebootRequested(resetFrame) {
		t.Fatalf("复位帧构造失败: err=%v", err)
	}
	if _, err := RemoteControlFrame(session, RemoteControlCommand{Action: RemoteControlReset, UseNewUpgradeID: true, UpgradeID: "NEW01"}); err == nil {
		t.Fatal("复位携带升级 ID 应被拒绝")
	}

	upgFrame, err := RemoteControlFrame(session, RemoteControlCommand{
		Action:          RemoteControlUpgradeMode1,
		UseNewUpgradeID: true,
		UpgradeID:       "SH10SP09",
	})
	if err != nil {
		t.Fatalf("升级模式一构造失败: %v", err)
	}
	cmd, err := ParseRemoteControl(upgFrame)
	if err != nil || cmd.Action != RemoteControlUpgradeMode1 || !cmd.UseNewUpgradeID || cmd.UpgradeID != "SH10SP09" {
		t.Fatalf("ParseRemoteControl 往返不一致: %+v err=%v", cmd, err)
	}

	if _, err := RemoteControlFrame(session, RemoteControlCommand{Action: RemoteControlUpgradeMode2, UseNewUpgradeID: true, UpgradeID: "TOO_LONG_ID"}); err == nil {
		t.Fatal("超过 8 位升级 ID 应被拒绝")
	}
	if _, err := RemoteControlFrame(session, RemoteControlCommand{Action: RemoteControlUpgradeMode2, UseNewUpgradeID: true, UpgradeID: "BAD ID"}); err == nil {
		t.Fatal("包含空格的升级 ID 应被拒绝")
	}
}

func TestTierRatiosJSONArrayCodec(t *testing.T) {
	in := TierRatios{100, 95, 90, 85, 80}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "[100,95,90,85,80]" {
		t.Fatalf("TierRatios 必须编码为整数数组，实际 %s", raw)
	}
	var out TierRatios
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解码合法整数数组失败: %v", err)
	}
	if out != in {
		t.Fatalf("TierRatios 解码不一致: got=%v want=%v", out, in)
	}
	for _, bad := range []string{`"ZGRkZGQ="`, `[100,90]`, `[100,90,80,70,256]`, `null`} {
		var tmp TierRatios
		if err := json.Unmarshal([]byte(bad), &tmp); err == nil {
			t.Fatalf("非法 TierRatios 输入 %s 应被拒绝", bad)
		}
	}
}
