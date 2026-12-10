package wallet

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

func TestUserTxnReplyUserIDIsDecimalString(t *testing.T) {
	const userID uint64 = (1 << 53) + 17
	reply := UserTxnReply{
		ID:                8,
		TxnNo:             "T1",
		UserID:            strconv.FormatUint(userID, 10),
		WalletAccountID:   3,
		Direction:         "in",
		AmountCents:       100,
		BalanceAfterCents: 100,
		BizType:           "recharge",
		CreatedAt:         time.Unix(1_700_000_000, 0).UTC(),
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		t.Fatalf("编码流水失败: %v", err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("解析流水失败: %v", err)
	}
	if len(payload["user_id"]) == 0 || payload["user_id"][0] != '"' {
		t.Fatalf("user_id 应为 JSON 字符串，实际 %s", payload["user_id"])
	}
	var got string
	if err := json.Unmarshal(payload["user_id"], &got); err != nil {
		t.Fatalf("读取 user_id 失败: %v", err)
	}
	if got != strconv.FormatUint(userID, 10) {
		t.Fatalf("user_id 往返丢精度: %s", got)
	}
	if len(payload["id"]) == 0 || payload["id"][0] == '"' || len(payload["wallet_account_id"]) == 0 || payload["wallet_account_id"][0] == '"' {
		t.Fatalf("自增主键应保持 JSON 数字: id=%s account=%s", payload["id"], payload["wallet_account_id"])
	}
}
