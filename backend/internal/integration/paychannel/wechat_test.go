package paychannel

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
	"net/http/httptest"
	"strconv"
	"strings"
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

func TestWechatQueryPaymentSignedTransaction(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name, field, value   string
		wantErr, paid, final bool
	}{
		{name: "到账", paid: true}, {name: "等待", field: "trade_state", value: "NOTPAY"},
		{name: "关闭", field: "trade_state", value: "CLOSED", final: true},
		{name: "商户不匹配", field: "mchid", value: "other", wantErr: true},
		{name: "应用不匹配", field: "appid", value: "other", wantErr: true},
		{name: "订单不匹配", field: "out_trade_no", value: "P999999", wantErr: true},
		{name: "交易号缺失", field: "transaction_id", wantErr: true},
		{name: "币种不符", field: "currency", value: "USD", wantErr: true},
		{name: "签名无效", field: "signature", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			order := "P123456"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.RequestURI() != "/v3/pay/transactions/out-trade-no/P123456?mchid=1900001" {
					t.Error("微信查单地址或查询参数错误")
				}
				fields := map[string]string{}
				for _, part := range strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "WECHATPAY2-SHA256-RSA2048 "), ",") {
					k, v, _ := strings.Cut(part, "=")
					fields[k] = strings.Trim(v, "\"")
				}
				msg := r.Method + "\n" + r.URL.RequestURI() + "\n" + fields["timestamp"] + "\n" + fields["nonce_str"] + "\n\n"
				digest := sha256.Sum256([]byte(msg))
				sig, err := base64.StdEncoding.DecodeString(fields["signature"])
				if err != nil || rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig) != nil {
					t.Error("商户签名必须覆盖含查询参数的请求地址")
				}
				amount := map[string]any{"total": 500, "currency": "CNY"}
				txn := map[string]any{"appid": "wx123456", "mchid": "1900001", "out_trade_no": order, "transaction_id": "WECHAT1", "trade_state": "SUCCESS", "trade_type": "JSAPI", "success_time": now, "payer": map[string]string{"openid": "payer"}, "amount": amount}
				switch tc.field {
				case "currency":
					amount["currency"] = tc.value
				case "", "signature":
				default:
					txn[tc.field] = tc.value
				}
				body, err := json.Marshal(txn)
				if err != nil {
					t.Error(err)
					return
				}
				ts := strconv.FormatInt(now.Unix(), 10)
				signed, err := signSHA256RSA(key, []byte(ts+"\nnonce\n"+string(body)+"\n"))
				if err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Wechatpay-Timestamp", ts)
				w.Header().Set("Wechatpay-Nonce", "nonce")
				w.Header().Set("Wechatpay-Serial", "PLAT")
				w.Header().Set("Wechatpay-Signature", signed)
				if tc.field == "signature" {
					body = append(body, ' ')
				}
				_, _ = w.Write(body)
			}))
			defer srv.Close()
			wc, err := NewWechatClient("wx123456", "1900001", "SERIAL", []byte("0123456789abcdef0123456789abcdef"), "https://example.com/notify", key, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			wc.SeedPlatformCert("PLAT", &key.PublicKey, now.Add(-time.Hour), now.Add(time.Hour))
			result, err := wc.QueryPayment(t.Context(), order)
			if (err != nil) != tc.wantErr || (result.Payment != nil) != tc.paid || result.FinalUnpaid != tc.final {
				t.Fatalf("查单结果 %+v, %v", result, err)
			}
			if tc.paid && (result.Payment.Cents != 500 || result.Payment.OpenID != "payer" || result.Payment.Transaction != "WECHAT1" || !result.Payment.At.Equal(now)) {
				t.Fatalf("到账字段不完整 %+v", result.Payment)
			}
		})
	}
}
