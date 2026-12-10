package session

import (
	"bytes"
	"context"
	"testing"
	"time"

	"wattharbor/internal/gateway/store"
	"wattharbor/internal/protocol/dc589"
)

type heartbeatTestConn struct{ bytes.Buffer }

func (*heartbeatTestConn) RemoteAddr() string { return "test" }
func (*heartbeatTestConn) Close() error       { return nil }
func (c *heartbeatTestConn) AsyncWrite(_ context.Context, data []byte) error {
	_, err := c.Write(data)
	return err
}

func TestHeartbeatReadPeriodRequiresMatchingAcceptedReply(t *testing.T) {
	state := heartbeatSettings{readPeriod: idleHeartbeatSecs}
	conn := &heartbeatTestConn{}
	audit := &store.SessionAudit{ID: [6]byte{1}}
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	request := func(period uint16) dc589.Frame {
		t.Helper()
		if err := state.request(context.Background(), conn, audit, period, now); err != nil {
			t.Fatal(err)
		}
		frame, ok, err := dc589.DecodeNextFrame(&conn.Buffer)
		if err != nil || !ok || frame.Command != dc589.CmdHeartbeatSetting || frame.Session == audit.ID {
			t.Fatalf("A6 应使用独立命令会话，解析 %v，错误 %v", frame, err)
		}
		return frame
	}
	reply := func(id [6]byte, result uint8) {
		state.accept(dc589.Frame{Command: dc589.CmdHeartbeatSettingReply, Session: id}, result, now)
	}
	short := request(chargingHeartbeatSecs)
	if err := state.request(context.Background(), conn, audit, chargingHeartbeatSecs, now.Add(2*time.Minute)); err != nil ||
		conn.Len() != 0 || state.readPeriod != idleHeartbeatSecs {
		t.Fatalf("未收到 A7 时不应重发或缩短读超时: %v", err)
	}
	reply(audit.ID, 0)
	reply(short.Session, 1)
	if state.readPeriod != idleHeartbeatSecs {
		t.Fatal("不匹配或被拒绝的回执不能缩短读超时")
	}
	if err := state.request(context.Background(), conn, audit, chargingHeartbeatSecs, now); err != nil || conn.Len() != 0 {
		t.Fatalf("拒绝后的等待期内不应重复下发 A6: %v", err)
	}
	now = now.Add(heartbeatSettingRetryInterval)
	shortAgain := request(chargingHeartbeatSecs)
	if shortAgain.Session == short.Session {
		t.Fatal("切换周期时须使用新的命令会话")
	}
	reply(short.Session, 0)
	reply(shortAgain.Session, 0xff)
	if state.readPeriod != idleHeartbeatSecs {
		t.Fatal("过时或无效回执不能缩短读超时")
	}
	reply(shortAgain.Session, 0)
	if state.readPeriod != chargingHeartbeatSecs {
		t.Fatal("匹配的成功回执应应用较短周期")
	}
	request(idleHeartbeatSecs)
	if state.readPeriod != idleHeartbeatSecs {
		t.Fatal("放宽超时应立即生效")
	}
}
