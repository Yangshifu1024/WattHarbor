package session

import (
	"context"
	"crypto/rand"
	"time"

	"wattharbor/internal/gateway/store"
	"wattharbor/internal/gateway/tcp"
	"wattharbor/internal/protocol/dc589"
)

const heartbeatSettingRetryInterval = time.Minute

// heartbeatSettings 仅由设备会话循环访问，记录当前读超时与最近一次 A6 的配对信息。
type heartbeatSettings struct {
	readPeriod      uint16
	requestedPeriod uint16
	requestSession  [6]byte
	awaitingReply   bool
	retryAt         time.Time
}

func (s *heartbeatSettings) request(ctx context.Context, conn tcp.SessionConn, audit *store.SessionAudit, period uint16, now time.Time) error {
	if period == s.requestedPeriod && (s.retryAt.IsZero() || now.Before(s.retryAt)) {
		return nil
	}
	var id [6]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	frame, err := dc589.SetHeartbeat(id, period, true)
	if err != nil {
		return err
	}
	if err := sendSessionFrame(ctx, conn, audit, frame); err != nil {
		return err
	}
	s.requestSession, s.requestedPeriod, s.awaitingReply = id, period, true
	s.retryAt = time.Time{}
	// 设备可能立即放慢心跳。收紧读超时则必须等到同一命令的成功回执。
	s.readPeriod = max(s.readPeriod, period)
	return nil
}

func (s *heartbeatSettings) accept(frame dc589.Frame, result uint8, now time.Time) {
	if !s.awaitingReply || frame.Command != dc589.CmdHeartbeatSettingReply || frame.Session != s.requestSession || result > 1 {
		return
	}
	s.awaitingReply = false
	if result == 0 {
		s.readPeriod = s.requestedPeriod
	} else {
		// 明确拒绝后允许同一周期重试。未回复的固件继续使用当前读超时。
		s.retryAt = now.Add(heartbeatSettingRetryInterval)
	}
}
