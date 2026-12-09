package manager

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"net"
	"sync/atomic"
	"testing"
	"time"

	protodc589 "wattharbor/internal/protocol/dc589"
	simdc589 "wattharbor/internal/simulator/dc589"
)

func startMockGateway(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go serveMockConn(c)
		}
	}()
	return ln.Addr().String(), &conns
}

func serveMockConn(c net.Conn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	var buf bytes.Buffer
	chunk := make([]byte, 512)
	for {
		for {
			f, ok, err := protodc589.DecodeNextFrame(&buf)
			if err != nil {
				return
			}
			if !ok {
				break
			}
			var resp []byte
			switch f.Command {
			case 0xa0:
				resp, _ = hex.DecodeString("EE0FA101020304050600261128213000A7")
			case 0xa8:
				resp, _ = hex.DecodeString("EE0EA9000000000000261128213000A9")
			case 0xa4:
				resp, _ = hex.DecodeString("EE09A500000000000001AD")
			}
			if len(resp) > 0 {
				if _, werr := c.Write(resp); werr != nil {
					return
				}
			}
		}
		n, err := r.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
		}
		if err != nil {
			return
		}
	}
}

func waitCondition(t *testing.T, timeout time.Duration, pred func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestManagerBatchPresetCloneAndImportExport(t *testing.T) {
	mgr := New()
	defer mgr.Close()

	if list := mgr.List(); list.Stats.Total != 0 || len(list.Items) != 0 {
		t.Fatalf("初始列表应为空: %+v", list)
	}

	gw, _ := startMockGateway(t)

	preset, err := mgr.CreateDevPreset(DevPresetRequest{Gateway: gw, AutoStart: false})
	if err != nil {
		t.Fatalf("导入预设失败: %v", err)
	}
	if preset.Created != 2 || preset.Skipped != 0 {
		t.Fatalf("首次预设计数异常: %+v", preset)
	}
	presetDup, err := mgr.CreateDevPreset(DevPresetRequest{Gateway: gw, AutoStart: false})
	if err != nil || presetDup.Created != 0 || presetDup.Skipped != 2 {
		t.Fatalf("重复导入预设应全部跳过: %+v err=%v", presetDup, err)
	}

	batch, err := mgr.BatchCreate(BatchCreateRequest{
		Count:        3,
		NamePrefix:   "批量桩",
		StartBoardID: "5348240514082700",
		Gateway:      gw,
		Ports:        4,
	})
	if err != nil || batch.Created != 3 {
		t.Fatalf("批量创建失败: %+v err=%v", batch, err)
	}
	if batch.Items[0].BoardID != "5348240514082700" || batch.Items[2].BoardID != "5348240514082702" {
		t.Fatalf("批量递增板号异常: %+v", batch.Items)
	}

	cloned, err := mgr.Clone(batch.Items[0].ID)
	if err != nil || cloned.Config.BoardID == batch.Items[0].BoardID {
		t.Fatalf("克隆失败或未生成新板号: %+v err=%v", cloned, err)
	}

	exported := mgr.ExportConfigs()
	if len(exported.Simulators) != 6 {
		t.Fatalf("导出数量应为 6: got %d", len(exported.Simulators))
	}

	replaced, err := mgr.ImportConfigs(ImportConfigRequest{
		Mode: "replace",
		Simulators: []CreateSimulatorRequest{
			{Name: "替换后设备", Gateway: gw, BoardID: "5348240514082999", Ports: 2},
		},
	})
	if err != nil || replaced.Created != 1 {
		t.Fatalf("替换导入失败: %+v err=%v", replaced, err)
	}
	if list := mgr.List(); list.Stats.Total != 1 || list.Items[0].BoardID != "5348240514082999" {
		t.Fatalf("替换后列表异常: %+v", list)
	}
}

func TestManagerHotUpdateVsReconnectAndConcurrentConnections(t *testing.T) {
	mgr := New()
	defer mgr.Close()

	gw, connCount := startMockGateway(t)

	d1, err := mgr.Create(CreateSimulatorRequest{
		Name:      "并发桩1",
		Gateway:   gw,
		BoardID:   "5348240514082652",
		Ports:     2,
		AutoStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := mgr.Create(CreateSimulatorRequest{
		Name:      "并发桩2",
		Gateway:   gw,
		BoardID:   "5348240514082653",
		Ports:     2,
		AutoStart: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	waitCondition(t, 3*time.Second, func() bool {
		l := mgr.List()
		return l.Stats.Online == 2 && l.Items[0].Registered && l.Items[0].TimeSynced
	}, "两台模拟器未能同时完成注册校时")

	beforeConns := connCount.Load()

	// 1. 运行期参数热更新：不得断开重建 TCP 连接
	cfg := d1.Config
	cfg.Name = "并发桩1-已改名"
	cfg.Scenario = string(simdc589.ScenarioByTime)
	cfg.HeartbeatSeconds = 20
	cfg.PowerDeciwatts = 2200
	updated, reconnected, err := mgr.Update(context.Background(), d1.ID, UpdateSimulatorRequest{
		Name:                  cfg.Name,
		Protocol:              cfg.Protocol,
		Gateway:               cfg.Gateway,
		BoardID:               cfg.BoardID,
		HardwareVersion:       cfg.HardwareVersion,
		SoftwareID:            cfg.SoftwareID,
		SoftwareVersion:       cfg.SoftwareVersion,
		ModuleID:              cfg.ModuleID,
		SIM:                   cfg.SIM,
		Signal:                cfg.Signal,
		Ports:                 cfg.Ports,
		HeartbeatSeconds:      cfg.HeartbeatSeconds,
		Scenario:              cfg.Scenario,
		ReconnectAfterSeconds: cfg.ReconnectAfterSeconds,
		FaultAfterSeconds:     cfg.FaultAfterSeconds,
		PowerDeciwatts:        cfg.PowerDeciwatts,
		ApplyPowerToPorts:     true,
	})
	if err != nil || reconnected {
		t.Fatalf("热更新不应重连: reconnected=%v err=%v", reconnected, err)
	}
	if updated.State.Ports[1].PowerDeciwatts != 2200 || connCount.Load() != beforeConns {
		t.Fatalf("热更新结果异常: power=%d conns=%d->%d", updated.State.Ports[1].PowerDeciwatts, beforeConns, connCount.Load())
	}

	// 2. 更改端口数：自动重建并重连
	updated2, reconnected2, err := mgr.Update(context.Background(), d2.ID, UpdateSimulatorRequest{
		Name:                  d2.Name,
		Protocol:              d2.Config.Protocol,
		Gateway:               d2.Config.Gateway,
		BoardID:               d2.Config.BoardID,
		HardwareVersion:       d2.Config.HardwareVersion,
		SoftwareID:            d2.Config.SoftwareID,
		SoftwareVersion:       d2.Config.SoftwareVersion,
		ModuleID:              d2.Config.ModuleID,
		SIM:                   d2.Config.SIM,
		Signal:                d2.Config.Signal,
		Ports:                 4,
		HeartbeatSeconds:      d2.Config.HeartbeatSeconds,
		Scenario:              d2.Config.Scenario,
		ReconnectAfterSeconds: d2.Config.ReconnectAfterSeconds,
		FaultAfterSeconds:     d2.Config.FaultAfterSeconds,
		PowerDeciwatts:        d2.Config.PowerDeciwatts,
	})
	if err != nil || !reconnected2 || len(updated2.State.Ports) != 4 {
		t.Fatalf("改端口数应触发重建重连并变为 4 端口: reconnected=%v ports=%d err=%v", reconnected2, len(updated2.State.Ports), err)
	}
	waitCondition(t, 3*time.Second, func() bool {
		return connCount.Load() > beforeConns && mgr.List().Stats.Online == 2
	}, "重建后未能重新上线")

	if res := mgr.StopAll(); res.Affected != 2 {
		t.Fatalf("StopAll 应停止 2 台: got %d", res.Affected)
	}
}
