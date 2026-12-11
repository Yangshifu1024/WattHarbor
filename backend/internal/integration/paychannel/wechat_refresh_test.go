package paychannel

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWechatSharedCertificateRefreshSurvivesFirstCallerCancellation(t *testing.T) {
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var response []byte
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if downloads.Add(1) == 1 {
			close(started)
		}
		select {
		case <-r.Context().Done():
			return
		case <-release:
			_, _ = w.Write(response)
		}
	}))
	defer server.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := NewWechatClient("wx123456", "1900001", "SERIAL123",
		[]byte("0123456789abcdef0123456789abcdef"), "https://pay.example.com/notify", key, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	client.SeedPlatformCert("KNOWN", &key.PublicKey, now.Add(-time.Hour), now.Add(time.Hour))
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	nonce := "123456789012"
	sealed := client.aead.Seal(nil, []byte(nonce), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil)
	response, err = json.Marshal(map[string]any{"data": []any{map[string]any{
		"serial_no": "NEW", "effective_time": cert.NotBefore, "expire_time": cert.NotAfter,
		"encrypt_certificate": map[string]string{"algorithm": "AEAD_AES_256_GCM", "nonce": nonce,
			"ciphertext": base64.StdEncoding.EncodeToString(sealed)},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	stamp := strconv.FormatInt(now.Unix(), 10)
	body := []byte("测试微信回执")
	digest := sha256.Sum256([]byte(stamp + "\nnonce\n" + string(body) + "\n"))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	header := make(http.Header)
	header.Set("Wechatpay-Timestamp", stamp)
	header.Set("Wechatpay-Nonce", "nonce")
	header.Set("Wechatpay-Serial", "KNOWN")
	header.Set("Wechatpay-Signature", base64.StdEncoding.EncodeToString(sig))
	unknown := header.Clone()
	unknown.Set("Wechatpay-Serial", "NEW")
	first, stopFirst := context.WithCancel(ctx)
	defer stopFirst()
	go func() { finished <- client.verifySignature(first, unknown, body) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("未知证书未触发刷新")
	}
	knownResult := make(chan error, 1)
	go func() { knownResult <- client.verifySignature(ctx, header, body) }()
	select {
	case err := <-knownResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("已知证书的验签等待证书网络刷新")
	}
	select {
	case err := <-finished:
		t.Fatalf("证书刷新闸门提前结束: %v", err)
	default:
	}
	stopFirst()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("首个请求取消后应单独退出: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("首个请求取消后仍在等待共享刷新")
	}
	go func() { finished <- client.verifySignature(ctx, unknown, body) }()
	unblock()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("其余请求应使用同一次刷新得到的新证书: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("共享刷新未完成")
	}
	unknown.Set("Wechatpay-Serial", "ABSENT")
	for range 2 {
		if err := client.verifySignature(ctx, unknown, body); err == nil {
			t.Fatal("清单未收录的证书不能通过验证")
		}
	}
	if n := downloads.Load(); n != 1 {
		t.Fatalf("成功刷新后的连续未命中不应再次下载，实际 %d 次", n)
	}

}
