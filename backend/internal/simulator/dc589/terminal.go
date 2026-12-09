package dc589

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

type terminalAction struct {
	Label    string
	Template string
}

var terminalActions = []terminalAction{
	{"调整功率", `{"type":"power","port":1,"power_deciwatts":1500}`},
	{"插入", `{"type":"plug","port":1}`},
	{"拔出", `{"type":"unplug","port":1}`},
	{"刷卡", `{"type":"card","port":1,"card":1}`},
	{"移卡", `{"type":"remove-card","port":1}`},
	{"查询余额", `{"type":"balance","card":1}`},
	{"本地启动", `{"type":"local-start","port":1,"consumer":0,"quantity":0,"card":0}`},
	{"设置端口故障", `{"type":"fault","port":1,"code":3}`},
	{"调整温度", `{"type":"temperature","temperature_c":25}`},
	{"调整电压", `{"type":"voltage","voltage_v":220}`},
	{"设置烟感", `{"type":"smoke","code":1}`},
	{"编辑参数表", ""},
	{"请求参数同步", `{"type":"request-config"}`},
	{"发送心跳", `{"type":"heartbeat"}`},
	{"请求校时", `{"type":"request-time"}`},
	{"断线重连", `{"type":"disconnect"}`},
	{"复位设备", `{"type":"restart"}`},
}

type termEditor struct {
	runes  []rune
	cursor int
}

func newTermEditor(text string) *termEditor {
	rs := []rune(text)
	return &termEditor{runes: rs, cursor: len(rs)}
}

func (e *termEditor) insert(text string) {
	used := len(string(e.runes))
	if used+len(text) > controlMaxBodyBytes {
		return
	}
	ins := []rune(text)
	next := make([]rune, 0, len(e.runes)+len(ins))
	next = append(next, e.runes[:e.cursor]...)
	next = append(next, ins...)
	next = append(next, e.runes[e.cursor:]...)
	e.runes = next
	e.cursor += len(ins)
}

func (e *termEditor) text() string {
	return string(e.runes)
}

type termSnapshot struct {
	snapshot *Snapshot
	page     int
	scroll   int
	inMenu   bool
	menuIdx  int
	editor   *termEditor
	notice   string
}

func (v *termSnapshot) apply(ctx context.Context, input chan<- ControlRequest, ev ControlEvent, refresh bool) {
	snap, errMsg, ok := ExecuteControl(ctx, input, ev)
	if !ok {
		v.snapshot = nil
		v.notice = "等待设备状态"
		return
	}
	if errMsg != "" {
		v.notice = errMsg
		return
	}
	v.snapshot = snap
	if !refresh {
		v.notice = "操作已提交"
	}
}

func (v *termSnapshot) render() string {
	var b strings.Builder
	b.WriteString("\x1b[H\x1b[2J")
	status := "DC589 离线"
	if v.snapshot != nil && v.snapshot.Online {
		status = "DC589 在线"
	}
	tabs := []string{"端口", "卡片", "参数", "待确认", "日志"}
	b.WriteString(status + "  ")
	for i, name := range tabs {
		if i == v.page {
			b.WriteString("\x1b[1;36m[" + name + "]\x1b[0m ")
		} else {
			b.WriteString(" " + name + "  ")
		}
	}
	b.WriteString("\r\n------------------------------------------------------------------------\r\n")

	var help string
	switch {
	case v.editor != nil:
		before := string(v.editor.runes[:v.editor.cursor])
		after := string(v.editor.runes[v.editor.cursor:])
		b.WriteString("事件参数:\r\n")
		b.WriteString(before + "│" + after + "\r\n")
		help = "Enter 提交  Esc 返回  Ctrl+U 清空"
	case v.inMenu:
		b.WriteString("设备操作:\r\n")
		for idx, act := range terminalActions {
			if idx == v.menuIdx {
				b.WriteString(fmt.Sprintf("\x1b[1;36m› %s\x1b[0m\r\n", act.Label))
			} else {
				b.WriteString(fmt.Sprintf("  %s\r\n", act.Label))
			}
		}
		help = "↑/↓ 选择  Enter 编辑  Esc 返回  q 退出"
	default:
		v.renderState(&b)
		help = "Tab 切页  ↑/↓ 滚动  m 操作  q 退出"
	}
	b.WriteString("------------------------------------------------------------------------\r\n")
	if v.notice != "" {
		b.WriteString(v.notice + "\r\n")
	} else {
		b.WriteString("\r\n")
	}
	b.WriteString(help)
	return b.String()
}

func (v *termSnapshot) renderState(b *strings.Builder) {
	if v.snapshot == nil {
		b.WriteString("等待设备状态\r\n")
		return
	}
	s := v.snapshot
	switch v.page {
	case 0:
		b.WriteString(fmt.Sprintf("%d °C  %d V  心跳 %d 秒\r\n", s.TemperatureC, s.VoltageV, s.HeartbeatSeconds))
		b.WriteString(fmt.Sprintf("%-4s %-8s %-8s %-10s %s\r\n", "端口", "状态", "插接", "功率 W", "当前卡号"))
		ports := make([]uint8, 0, len(s.Ports))
		for p := range s.Ports {
			ports = append(ports, p)
		}
		sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
		for _, port := range ports {
			phys := s.Ports[port]
			var active bool
			for _, c := range s.Charging {
				if c.Port == port {
					active = true
					break
				}
			}
			state := "空闲"
			if phys.Fault != 0 {
				state = fmt.Sprintf("故障 %d", phys.Fault)
			} else if active {
				state = "充电"
			}
			connText := "已拔出"
			if phys.Connected {
				connText = "已插入"
			}
			power := 0.0
			if active {
				power = float64(phys.EffectivePower()) / 10.0
			}
			cardText := "—"
			if phys.PresentCard != 0 {
				cardText = fmt.Sprintf("%d", phys.PresentCard)
			}
			b.WriteString(fmt.Sprintf("%-4d %-8s %-8s %-10.1f %s\r\n", port, state, connText, power, cardText))
		}
	case 1:
		b.WriteString("平台应答:\r\n")
		b.WriteString(fmt.Sprintf("%-14s %-8s %-10s %s\r\n", "卡号", "状态", "余额 元", "刷卡"))
		cards := make([]uint32, 0, len(s.Cards))
		for c := range s.Cards {
			cards = append(cards, c)
		}
		sort.Slice(cards, func(i, j int) bool { return cards[i] < cards[j] })
		for _, c := range cards {
			st := s.Cards[c]
			validText := "无效"
			if st.Valid {
				validText = "有效"
			}
			deniedText := "—"
			if st.Denied {
				deniedText = "拒绝"
			}
			b.WriteString(fmt.Sprintf("%-14d %-8s %-10.1f %s\r\n", c, validText, float64(st.BalanceTenths)/10.0, deniedText))
		}
	case 2:
		b.WriteString(fmt.Sprintf("%s · 移除检测功率 %.1f W\r\n", s.Terminal.BoardID, float64(s.RemovePowerDeciwatts)/10.0))
		raw, _ := json.MarshalIndent(s.Config, "", "  ")
		lines := strings.Split(string(raw), "\n")
		v.writeScrolledLines(b, lines)
	case 3:
		b.WriteString("待确认报告:\r\n")
		b.WriteString(fmt.Sprintf("本地启动 B4  %d\r\n充电结束 BB  %d\r\n设备故障 C0  %d\r\n", s.Terminal.Starts, s.Terminal.Ends, s.Terminal.Faults))
	default:
		b.WriteString("最近会话事件:\r\n")
		rev := make([]string, len(s.Terminal.Log))
		for i := range s.Terminal.Log {
			rev[i] = s.Terminal.Log[len(s.Terminal.Log)-1-i]
		}
		v.writeScrolledLines(b, rev)
	}
}

func (v *termSnapshot) writeScrolledLines(b *strings.Builder, lines []string) {
	if v.scroll >= len(lines) {
		return
	}
	for _, line := range lines[v.scroll:] {
		b.WriteString(line + "\r\n")
	}
}

func (v *termSnapshot) handleKey(ctx context.Context, input chan<- ControlRequest, seq string) (bool, error) {
	if seq == "\x03" {
		return true, nil
	}
	if v.editor != nil {
		switch seq {
		case "\x1b":
			v.editor = nil
		case "\r", "\n":
			ev, err := ParseControlEvent([]byte(v.editor.text()))
			if err != nil {
				v.notice = fmt.Sprintf("事件格式错误 · %v", err)
			} else {
				v.editor = nil
				v.apply(ctx, input, ev, false)
			}
		case "\x15": // Ctrl+U
			v.editor.runes = nil
			v.editor.cursor = 0
		case "\x7f", "\b":
			if v.editor.cursor > 0 {
				v.editor.cursor--
				v.editor.runes = append(v.editor.runes[:v.editor.cursor], v.editor.runes[v.editor.cursor+1:]...)
			}
		case "\x1b[3~":
			if v.editor.cursor < len(v.editor.runes) {
				v.editor.runes = append(v.editor.runes[:v.editor.cursor], v.editor.runes[v.editor.cursor+1:]...)
			}
		case "\x1b[D":
			if v.editor.cursor > 0 {
				v.editor.cursor--
			}
		case "\x1b[C":
			if v.editor.cursor < len(v.editor.runes) {
				v.editor.cursor++
			}
		case "\x1b[H":
			v.editor.cursor = 0
		case "\x1b[F":
			v.editor.cursor = len(v.editor.runes)
		default:
			if !strings.HasPrefix(seq, "\x1b") && len(seq) > 0 && seq[0] >= 0x20 {
				v.editor.insert(seq)
			}
		}
		return false, nil
	}
	if v.inMenu {
		switch seq {
		case "q":
			return true, nil
		case "\x1b":
			v.inMenu = false
		case "\x1b[A":
			if v.menuIdx > 0 {
				v.menuIdx--
			}
		case "\x1b[B":
			if v.menuIdx < len(terminalActions)-1 {
				v.menuIdx++
			}
		case "\r", "\n":
			act := terminalActions[v.menuIdx]
			tmpl := act.Template
			if tmpl == "" {
				if v.snapshot == nil {
					v.notice = "等待读取参数表"
					return false, nil
				}
				payload, err := json.Marshal(struct {
					Type   string `json:"type"`
					Config any    `json:"config"`
				}{Type: "config", Config: v.snapshot.Config})
				if err != nil {
					return false, err
				}
				tmpl = string(payload)
			}
			v.inMenu = false
			v.editor = newTermEditor(tmpl)
		}
		return false, nil
	}

	switch seq {
	case "q":
		return true, nil
	case "m":
		v.inMenu = true
		v.menuIdx = 0
	case "\t":
		v.page = (v.page + 1) % 5
		v.scroll = 0
	case "\x1b[B":
		if v.scroll < 200 {
			v.scroll++
		}
	case "\x1b[A":
		if v.scroll > 0 {
			v.scroll--
		}
	}
	return false, nil
}

// runTerminal 启动基于 ANSI 终端的设备交互界面，与 HTTP 控制共用设备事件队列。
func runTerminal(ctx context.Context, input chan<- ControlRequest) error {
	inFd := int(os.Stdin.Fd())
	outFd := int(os.Stdout.Fd())
	if !term.IsTerminal(inFd) || !term.IsTerminal(outFd) {
		return errors.New("--tui 需要交互终端")
	}
	oldState, err := term.MakeRaw(inFd)
	if err != nil {
		return fmt.Errorf("初始化终端失败: %w", err)
	}
	defer func() {
		fmt.Print("\x1b[?2004l\x1b[?25h\x1b[?1049l")
		_ = term.Restore(inFd, oldState)
	}()
	fmt.Print("\x1b[?1049h\x1b[?25l\x1b[?2004h")

	keyCh := make(chan string, 32)
	readErr := make(chan error, 1)
	go readTerminalKeys(ctx, keyCh, readErr)

	refresh := time.NewTicker(750 * time.Millisecond)
	defer refresh.Stop()

	var view termSnapshot
	view.apply(ctx, input, ControlEvent{Type: "state"}, true)
	fmt.Print(view.render())

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-readErr:
			return err
		case <-refresh.C:
			view.apply(ctx, input, ControlEvent{Type: "state"}, true)
			fmt.Print(view.render())
		case seq := <-keyCh:
			if strings.HasPrefix(seq, "\x1b[200~") {
				paste := strings.TrimSuffix(strings.TrimPrefix(seq, "\x1b[200~"), "\x1b[201~")
				if view.editor != nil {
					view.editor.insert(paste)
				}
			} else {
				quit, err := view.handleKey(ctx, input, seq)
				if err != nil {
					return err
				}
				if quit {
					return nil
				}
			}
			fmt.Print(view.render())
		}
	}
}

func readTerminalKeys(ctx context.Context, out chan<- string, errCh chan<- error) {
	buf := make([]byte, 256)
	var acc []byte
	for {
		n, err := os.Stdin.Read(buf)
		if n > 0 {
			acc = append(acc, buf[:n]...)
			for len(acc) > 0 {
				if bytes.HasPrefix(acc, []byte("\x1b[200~")) {
					endIdx := bytes.Index(acc, []byte("\x1b[201~"))
					if endIdx < 0 {
						break
					}
					pkt := string(acc[:endIdx+6])
					acc = acc[endIdx+6:]
					select {
					case out <- pkt:
					case <-ctx.Done():
						return
					}
					continue
				}
				seqLen := 1
				if acc[0] == 0x1b && len(acc) >= 3 && acc[1] == '[' {
					seqLen = 3
					for seqLen < len(acc) && acc[seqLen-1] < 0x40 {
						seqLen++
					}
					if seqLen > len(acc) {
						seqLen = len(acc)
					}
				} else if acc[0] >= 0x80 {
					_, sz := utf8.DecodeRune(acc)
					if sz == 1 && !utf8.FullRune(acc) {
						break
					}
					seqLen = sz
				}
				pkt := string(acc[:seqLen])
				acc = acc[seqLen:]
				select {
				case out <- pkt:
				case <-ctx.Done():
					return
				}
			}
		}
		if err != nil {
			errCh <- fmt.Errorf("读取终端输入失败: %w", err)
			return
		}
	}
}
