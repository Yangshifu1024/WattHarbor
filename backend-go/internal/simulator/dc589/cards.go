package dc589

import "wattharbor/internal/protocol/dc589"

// CardStatus 描述与控制接口一致的最新平台卡状态缓存。
type CardStatus struct {
	// Valid 表示平台报告卡片是否有效。
	Valid bool `json:"valid"`
	// BalanceTenths 为卡余额，单位 0.1 元。
	BalanceTenths uint16 `json:"balance_tenths"`
	// Denied 表示最近状态是否源于 BD 刷卡拒绝。
	Denied bool `json:"denied"`
}

// Cards 保存本地刷卡申报金额及按卡号索引的最新平台应答缓存。
type Cards struct {
	// DebitTenths 为本地 B6 申报扣费金额，单位 0.1 元。
	DebitTenths uint8 `json:"debit_tenths"`
	// Statuses 按 32 位卡号索引最近一次收到的 BD/D1 状态。
	Statuses map[uint32]CardStatus `json:"statuses"`
}

// DefaultCards 返回默认扣费 1.0 元且无缓存记录的卡状态集合。
func DefaultCards() Cards {
	return Cards{
		DebitTenths: 10,
		Statuses:    make(map[uint32]CardStatus),
	}
}

// Record 用最新平台 BD 或 D1 应答更新指定卡号的缓存视图。
func (c *Cards) Record(reply dc589.CardStatusReply) {
	if c.Statuses == nil {
		c.Statuses = make(map[uint32]CardStatus)
	}
	c.Statuses[reply.Card] = CardStatus{
		Valid:         reply.Valid,
		BalanceTenths: reply.BalanceTenths,
		Denied:        reply.Denied,
	}
}
