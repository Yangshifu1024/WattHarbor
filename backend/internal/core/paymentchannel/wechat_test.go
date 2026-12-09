package paymentchannel

import (
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestWechatNotificationVerifyAndDecryptAESGCM(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成测试 RSA 密钥失败: %v", err)
	}
	platPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("生成测试平台密钥失败: %v", err)
	}
	apiv3 := []byte("0123456789abcdef0123456789abcdef")
	wc, err := NewWechatClient("wx123456", "1900001", "SERIAL123", apiv3, "https://pay.example.com/notify", priv, "https://api.mch.weixin.qq.com", nil)
	if err != nil {
		t.Fatalf("NewWechatClient 失败: %v", err)
	}
	now := time.Now().UTC()
	wc.SeedPlatformCert("PLATSERIAL1", &platPriv.PublicKey, now.Add(-time.Hour), now.Add(time.Hour))

	plainTxn, err := json.Marshal(map[string]any{
		"mchid":          "1900001",
		"appid":          "wx123456",
		"out_trade_no":   "P123456",
		"transaction_id": "WXTX999",
		"trade_state":    "SUCCESS",
		"trade_type":     "JSAPI",
		"success_time":   now.Format(time.RFC3339),
		"payer":          map[string]string{"openid": "oUser1"},
		"amount":         map[string]any{"total": 500, "currency": "CNY"},
	})
	if err != nil {
		t.Fatalf("编码明文失败: %v", err)
	}

	blk, _ := aes.NewCipher(apiv3)
	aead, _ := cipher.NewGCM(blk)
	nonce := "123456789012"
	aad := "transaction"
	ct := aead.Seal(nil, []byte(nonce), plainTxn, []byte(aad))

	notifyBody, _ := json.Marshal(map[string]any{
		"event_type": "TRANSACTION.SUCCESS",
		"resource": map[string]string{
			"algorithm":       "AEAD_AES_256_GCM",
			"associated_data": aad,
			"nonce":           nonce,
			"ciphertext":      base64.StdEncoding.EncodeToString(ct),
		},
	})

	ts := strconv.FormatInt(now.Unix(), 10)
	hdrNonce := "nonce-abc-123"
	msg := ts + "\n" + hdrNonce + "\n" + string(notifyBody) + "\n"
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, platPriv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("生成测试平台签名失败: %v", err)
	}

	hdrs := http.Header{}
	hdrs.Set("Wechatpay-Timestamp", ts)
	hdrs.Set("Wechatpay-Nonce", hdrNonce)
	hdrs.Set("Wechatpay-Serial", "platserial1")
	hdrs.Set("Wechatpay-Signature", base64.StdEncoding.EncodeToString(sig))

	verified, err := wc.VerifyPayment(context.Background(), hdrs, notifyBody)
	if err != nil {
		t.Fatalf("VerifyPayment 失败: %v", err)
	}
	if verified.OrderNo != "P123456" || verified.Transaction != "WXTX999" || verified.OpenID != "oUser1" || verified.Cents != 500 {
		t.Fatalf("解密或核对结果异常: %+v", verified)
	}

	// 篡改请求体必须验签失败。
	if _, err := wc.VerifyPayment(context.Background(), hdrs, append(notifyBody, ' ')); err == nil {
		t.Fatal("篡改报文必须验签失败")
	}
}
