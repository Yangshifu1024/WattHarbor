package userapi

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/integration/paychannel"
	"wattharbor/internal/platform/mysql"
)

const (
	notifyAppID    = "wx123456"
	notifyMerchant = "1900001"
	notifyKey      = "0123456789abcdef0123456789abcdef"
	notifySerial   = "ABC123"
	notifyOpenID   = "payer-private-id"
)

func TestWechatNotifyStorageFailureRetries(t *testing.T) {
	post := newSignedNotifyClient(t)
	post(context.Background(), "NOTIFY0", "P1001", "WX1001", 100, http.StatusServiceUnavailable)
}

func TestWechatNotifyAcknowledgmentIntegration(t *testing.T) {
	url := os.Getenv("TEST_MYSQL_URL")
	if url == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过微信支付通知真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sqlDB, err := mysql.Connect(ctx, url, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatalf("连接测试 MySQL 失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	conn, err := mysql.WrapLaravelDB(sqlDB, db.MySQL)
	if err != nil {
		t.Fatalf("包装测试连接失败: %v", err)
	}
	ctx = mysql.AttachContext(ctx, conn)
	post := newSignedNotifyClient(t)
	intentID := uuid.NewString()
	orderNo := "P" + intentID
	transaction := "WX" + intentID
	rollback := errors.New("回滚支付测试夹具")
	err = db.Transaction(ctx, func(ctx context.Context) error {
		const userID uint64 = 9007199254741111
		post(ctx, "NOTIFY-MISSING", orderNo, transaction, 100, http.StatusServiceUnavailable)
		paymentID, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
			"order_no": orderNo, "biz_id": 0, "biz_type": "charge", "user_id": userID, "pay_method": "wechat",
			"status": "initiated", "total_cents": 100,
		})
		if err != nil {
			t.Fatalf("保存支付单失败: %v", err)
		}
		post(ctx, "NOTIFY-NO-INTENT", orderNo, transaction, 99, http.StatusServiceUnavailable)
		if err := db.Table("charge_payment_intent").Insert(ctx, db.Values{
			"intent_id": intentID, "client_request_id": intentID, "payment_order_id": paymentID,
			"merchant_order_no": orderNo, "user_id": userID, "openid": []byte(notifyOpenID),
			"device_id": "notify-test", "port_no": 1, "port_code": intentID, "station_id": 1, "pricing_rule_id": 1,
			"pricing_rule_version": 1, "pricing_snapshot": "{}", "estimated_kwh": 0, "estimated_minutes": 1,
			"electric_cents": 100, "service_cents": 0, "total_cents": 100, "charge_mode": 1, "charge_quantity": 1,
			"status": "expired", "expires_at": time.Now().UTC().Add(-time.Hour),
		}); err != nil {
			t.Fatalf("保存支付意向失败: %v", err)
		}

		for range 2 {
			post(ctx, "NOTIFY-MISMATCH", orderNo, transaction, 99, http.StatusNoContent)
		}
		var status string
		var paid int64
		var refunds, receipts int
		if err := db.From(ctx).QueryRowContext(ctx, "SELECT status, paid_cents FROM payment_order WHERE id = ?", paymentID).
			Scan(&status, &paid); err != nil || status != "initiated" || paid != 0 {
			t.Fatalf("不一致通知不得更新支付单: status=%s paid=%d err=%v", status, paid, err)
		}
		after, err := db.Table("audit_log").
			WhereEq("request_id", "NOTIFY-MISMATCH").WhereEq("target_id", strconv.FormatInt(paymentID, 10)).
			Value[string](ctx, "after_json")
		if err != nil || !strings.Contains(after, orderNo) || !strings.Contains(after, "amount_mismatch") || strings.Contains(after, notifyOpenID) {
			t.Fatalf("拒绝审计缺失或字段错误: %s %v", after, err)
		}
		if refunds, err = db.Table("refund_record").WhereEq("payment_order_id", paymentID).Count(ctx); err != nil || refunds != 0 {
			t.Fatalf("不一致通知不得安排退款: refunds=%d err=%v", refunds, err)
		}
		if receipts, err = db.Table("payment_callback_idempotent").WhereEq("wechat_transaction_id", transaction).Count(ctx); err != nil || receipts != 0 {
			t.Fatalf("不一致通知不得写入到账幂等凭据: receipts=%d err=%v", receipts, err)
		}

		for range 2 {
			post(ctx, "NOTIFY-ACCEPTED", orderNo, transaction, 100, http.StatusNoContent)
		}
		post(ctx, "NOTIFY-PAID-MISMATCH", orderNo, transaction, 99, http.StatusNoContent)
		post(ctx, "NOTIFY-OTHER-TRANSACTION", orderNo, transaction+"-other", 99, http.StatusServiceUnavailable)
		if err := db.From(ctx).QueryRowContext(ctx, "SELECT status, paid_cents FROM payment_order WHERE id = ?", paymentID).
			Scan(&status, &paid); err != nil || status != "paid" || paid != 100 {
			t.Fatalf("合法通知应确认到账: status=%s paid=%d err=%v", status, paid, err)
		}
		if refunds, err = db.Table("refund_record").WhereEq("payment_order_id", paymentID).Count(ctx); err != nil || refunds != 1 {
			t.Fatalf("过期到账重放只能安排一次退款: refunds=%d err=%v", refunds, err)
		}
		if receipts, err = db.Table("payment_callback_idempotent").WhereEq("wechat_transaction_id", transaction).Count(ctx); err != nil || receipts != 1 {
			t.Fatalf("合法通知重放只能保存一条到账凭据: receipts=%d err=%v", receipts, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("测试支付事务异常: %v", err)
	}
	count, err := db.Table("payment_order").WhereEq("order_no", orderNo).Count(ctx)
	if err != nil || count != 0 {
		t.Fatalf("测试付款夹具未回滚: count=%d err=%v", count, err)
	}
}

func newSignedNotifyClient(t *testing.T) func(context.Context, string, string, string, int, int) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	wechat, err := paychannel.NewWechatClient(notifyAppID, notifyMerchant, notifySerial, []byte(notifyKey),
		"https://merchant.example/notify", key, "https://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher([]byte(notifyKey))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	wechat.SeedPlatformCert(notifySerial, &key.PublicKey, now.Add(-time.Hour), now.Add(time.Hour))
	app := mountUserApp(t, paychannel.NewWechatProviderForTest(wechat))
	return func(ctx context.Context, notifyID, orderNo, transaction string, cents, wantStatus int) {
		t.Helper()
		plain, err := json.Marshal(map[string]any{
			"mchid": notifyMerchant, "appid": notifyAppID, "out_trade_no": orderNo, "transaction_id": transaction,
			"trade_state": "SUCCESS", "trade_type": "JSAPI", "success_time": now,
			"payer": map[string]string{"openid": notifyOpenID}, "amount": map[string]any{"total": cents, "currency": "CNY"},
		})
		if err != nil {
			t.Fatal(err)
		}
		nonce := rand.Text()[:aead.NonceSize()]
		ciphertext := aead.Seal(nil, []byte(nonce), plain, nil)
		body, err := json.Marshal(map[string]any{
			"id": notifyID, "event_type": "TRANSACTION.SUCCESS",
			"resource": map[string]string{
				"algorithm": "AEAD_AES_256_GCM", "nonce": nonce, "ciphertext": base64.StdEncoding.EncodeToString(ciphertext),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ts := strconv.FormatInt(now.Unix(), 10)
		digest := sha256.Sum256([]byte(ts + "\n" + nonce + "\n" + string(body) + "\n"))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/public/payments/wechat/callback", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Wechatpay-Serial", notifySerial)
		req.Header.Set("Wechatpay-Nonce", nonce)
		req.Header.Set("Wechatpay-Timestamp", ts)
		req.Header.Set("Wechatpay-Signature", base64.StdEncoding.EncodeToString(signature))
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != wantStatus || (wantStatus == http.StatusNoContent && rec.Body.Len() != 0) {
			t.Fatalf("%s 通知应返回 %d，实际 %d body=%q", notifyID, wantStatus, rec.Code, rec.Body.String())
		}
	}
}
