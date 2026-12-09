// Package dc589 实现二轮车充电桩 DC589 二进制协议的纯帧编解码、TCP 分帧定界与平台/设备报文解析。
// 本包零数据库、零网络依赖，可由 Gateway、Simulator 与业务规则安全共用。
package dc589

import (
	"bytes"
	"errors"
	"fmt"
)

// MaxPortCount 为 DC589 协议单设备支持的最大充电端口数。
const MaxPortCount uint8 = 20

const (
	frameStart    uint8 = 0xee
	frameOverhead       = 8 // LEN 覆盖：1 字节命令 + 6 字节会话 + 1 字节校验和
	framePrefix         = 2 // SOP + LEN
	maxPayloadLen       = 255 - frameOverhead
)

var (
	// ErrHeader 表示帧起始字节不是 0xEE 或输入不足最短帧长。
	ErrHeader = errors.New("DC589 帧头无效")
	// ErrLength 表示 LEN 小于最小开销、实际长度不符或载荷超过 247 字节上限。
	ErrLength = errors.New("DC589 帧长无效")
	// ErrChecksum 表示异或校验和与帧尾字节不匹配。
	ErrChecksum = errors.New("DC589 校验和不匹配")
)

// PayloadError 表示具体命令的载荷长度、BCD 编码或字段取值违反 DC589 协议约束。
type PayloadError struct {
	// Field 描述发生违规的报文或字段。
	Field string
}

func (e *PayloadError) Error() string {
	return "DC589 载荷无效：" + e.Field
}

func payloadErr(field string) error {
	return &PayloadError{Field: field}
}

// Frame 表示拆包或待编码的单帧 DC589 协议数据。
type Frame struct {
	// Command 为指令码，决定 Data 的字段布局。
	Command uint8
	// Session 为 6 字节命令会话号；主动上报填全零，应答回显请求方会话号。
	Session [6]byte
	// Data 为不含命令、会话与校验和的原始载荷字节，最长 247 字节。
	Data []byte
}

// Encode 将 Frame 编码为完整线路字节序列；载荷超过 247 字节时返回 ErrLength。
func Encode(f Frame) ([]byte, error) {
	if len(f.Data) > maxPayloadLen {
		return nil, ErrLength
	}
	frameLen := uint8(len(f.Data) + frameOverhead)
	raw := make([]byte, 0, framePrefix+int(frameLen))
	raw = append(raw, frameStart, frameLen, f.Command)
	raw = append(raw, f.Session[:]...)
	raw = append(raw, f.Data...)
	raw = append(raw, checksum(raw[1:]))
	return raw, nil
}

// Decode 解码恰好包含一帧的原始字节序列，校验起始符、LEN 与 XOR 校验和，并保留未知指令原样载荷。
func Decode(raw []byte) (Frame, error) {
	if len(raw) < framePrefix+frameOverhead {
		return Frame{}, ErrHeader
	}
	totalLen, ok, err := FramedLength(raw)
	if err != nil {
		return Frame{}, err
	}
	if !ok || totalLen != len(raw) {
		return Frame{}, ErrLength
	}
	tail := len(raw) - 1
	if checksum(raw[1:tail]) != raw[tail] {
		return Frame{}, ErrChecksum
	}
	var session [6]byte
	copy(session[:], raw[3:9])
	data := make([]byte, tail-9)
	copy(data, raw[9:tail])
	return Frame{
		Command: raw[2],
		Session: session,
		Data:    data,
	}, nil
}

// FramedLength 根据字节流前缀的两字节判断单帧总长度（最大 257 字节）。
// 字节不足 2 字节时返回 (0, false, nil)；起始符或最小长度非法立即返回错误；合法前缀返回 (总帧长, true, nil)。
func FramedLength(prefix []byte) (int, bool, error) {
	if len(prefix) < 2 {
		return 0, false, nil
	}
	if prefix[0] != frameStart {
		return 0, false, ErrHeader
	}
	length := int(prefix[1])
	if length < frameOverhead {
		return 0, false, ErrLength
	}
	return framePrefix + length, true, nil
}

// DecodeNextFrame 从流式缓冲区提取并消费一帧；半帧时返回 ok=false 且不消耗缓冲。
func DecodeNextFrame(buf *bytes.Buffer) (Frame, bool, error) {
	raw := buf.Bytes()
	totalLen, ok, err := FramedLength(raw)
	if err != nil {
		return Frame{}, false, err
	}
	if !ok || len(raw) < totalLen {
		return Frame{}, false, nil
	}
	frame, err := Decode(raw[:totalLen])
	if err != nil {
		return Frame{}, false, err
	}
	buf.Next(totalLen)
	return frame, true, nil
}

// EqualReports 判断两帧是否语义相等（辅助测试断言）。
func (f Frame) Equal(other Frame) bool {
	return f.Command == other.Command && f.Session == other.Session && bytes.Equal(f.Data, other.Data)
}

func checksum(data []byte) uint8 {
	var sum uint8
	for _, b := range data {
		sum ^= b
	}
	return sum
}

func fmtHexByte(b uint8) string {
	return fmt.Sprintf("0x%02X", b)
}
