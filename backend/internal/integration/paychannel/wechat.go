package paychannel

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxWechatPayload = 1 << 20
	clockWindowSec   = 300
	certRefreshEvery = 12 * time.Hour
	certRetryBackoff = 20 * time.Second
	certFetchTimeout = 7 * time.Second
)

// WechatConfig 描述微信直连商户私钥、证书序号、APIv3 密钥与通知地址。
type WechatConfig struct {
	MerchantID     string
	CertSerial     string
	APIv3Key       string
	PrivateKeyPath string
	NotifyURL      string
}

type platformCert struct {
	pub       *rsa.PublicKey
	effective time.Time
	expires   time.Time
}

func (c platformCert) active(at time.Time) bool {
	return !at.Before(c.effective) && at.Before(c.expires)
}

type encryptedResource struct {
	Algorithm      string `json:"algorithm"`
	AssociatedData string `json:"associated_data"`
	Nonce          string `json:"nonce"`
	Ciphertext     string `json:"ciphertext"`
}

// WechatClient 封装微信支付 v3 商户签名、AEAD_AES_256_GCM 解密与平台证书验签轮换。
type WechatClient struct {
	mchid      string
	appID      string
	serial     string
	notifyURL  string
	privKey    *rsa.PrivateKey
	aead       cipher.AEAD
	origin     *url.URL
	httpClient *http.Client

	mu                 sync.RWMutex
	certs              map[string]platformCert
	updatedAt          time.Time
	lastRefreshAttempt time.Time
	refreshDone        chan struct{}
}

// OpenWechat 读取商户配置、私钥并首次拉取微信平台证书，初始化直连客户端。
func OpenWechat(ctx context.Context, appID string, cfg WechatConfig) (*WechatClient, error) {
	if !alphaDigits(cfg.MerchantID) {
		return nil, errors.New("微信商户号未配置或无效")
	}
	if !alphaDigits(cfg.CertSerial) {
		return nil, errors.New("微信商户证书编号未配置或无效")
	}
	if cfg.APIv3Key == "" {
		return nil, errors.New("微信 APIv3 密钥未配置")
	}
	if strings.TrimSpace(cfg.PrivateKeyPath) == "" {
		return nil, errors.New("微信商户私钥路径未配置")
	}
	if !alphaDigits(appID) {
		return nil, errors.New("微信支付应用 ID 未配置或无效")
	}
	notifyParsed, err := url.Parse(cfg.NotifyURL)
	if err != nil || notifyParsed.Scheme != "https" || notifyParsed.Host == "" ||
		notifyParsed.User != nil || notifyParsed.Fragment != "" {
		return nil, errors.New("微信支付通知地址未配置或无效")
	}
	pemBytes, err := os.ReadFile(cfg.PrivateKeyPath)
	if err != nil {
		return nil, errors.New("无法读取微信商户私钥")
	}
	privKey, err := parseRSAPrivateKeyPEM(pemBytes)
	if err != nil {
		return nil, err
	}
	client, err := NewWechatClient(appID, cfg.MerchantID, cfg.CertSerial, []byte(cfg.APIv3Key), notifyParsed.String(), privKey, "https://api.mch.weixin.qq.com", nil)
	if err != nil {
		return nil, err
	}
	if err := client.refreshCerts(ctx, nil); err != nil {
		return nil, err
	}
	return client, nil
}

// NewWechatClient 使用已解析密钥与可选自定义根地址构造微信客户端（便于测试与注入）。
func NewWechatClient(appID, mchid, serial string, apiv3Key []byte, notifyURL string, privKey *rsa.PrivateKey, originStr string, seedCerts map[string]platformCert) (*WechatClient, error) {
	if len(apiv3Key) != 32 {
		return nil, errors.New("微信 APIv3 密钥须为 32 字节")
	}
	blk, err := aes.NewCipher(apiv3Key)
	if err != nil {
		return nil, errors.New("微信 APIv3 密钥无效")
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	origin, err := url.Parse(originStr)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	hc := &http.Client{
		Transport: tr,
		Timeout:   certFetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	slots := make(map[string]platformCert, len(seedCerts))
	var updated time.Time
	for k, v := range seedCerts {
		slots[strings.ToUpper(k)] = v
		updated = time.Now()
	}
	return &WechatClient{
		mchid:      mchid,
		appID:      appID,
		serial:     serial,
		notifyURL:  notifyURL,
		privKey:    privKey,
		aead:       aead,
		origin:     origin,
		httpClient: hc,
		certs:      slots,
		updatedAt:  updated,
	}, nil
}

// SeedPlatformCert 供单测预置有效或轮换后的平台公钥证书。
func (w *WechatClient) SeedPlatformCert(serial string, pub *rsa.PublicKey, effective, expires time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.certs[strings.ToUpper(serial)] = platformCert{
		pub:       pub,
		effective: effective,
		expires:   expires,
	}
	w.updatedAt = time.Now()
}

// Prepay 调用微信 JSAPI 下单接口并签发小程序调起支付参数。
func (w *WechatClient) Prepay(ctx context.Context, req PrepayRequest) (PrepayReply, error) {
	if !validWechatOrderNo(req.OrderNo) || req.OpenID == "" || req.Cents <= 0 || !req.ExpiresAt.After(time.Now().UTC()) {
		return PrepayReply{}, errors.New("微信预支付参数无效")
	}
	bodyBytes, err := json.Marshal(map[string]any{
		"appid":        w.appID,
		"mchid":        w.mchid,
		"description":  "电瓶车充电",
		"out_trade_no": req.OrderNo,
		"time_expire":  req.ExpiresAt.UTC().Format(time.RFC3339),
		"notify_url":   w.notifyURL,
		"amount":       map[string]any{"total": req.Cents, "currency": "CNY"},
		"payer":        map[string]any{"openid": req.OpenID},
	})
	if err != nil {
		return PrepayReply{}, err
	}
	resp, err := w.doSignedRequest(ctx, http.MethodPost, []string{"v3", "pay", "transactions", "jsapi"}, bodyBytes, nil)
	if err != nil {
		return PrepayReply{}, err
	}
	if resp.status < 200 || resp.status >= 300 {
		return PrepayReply{}, fmt.Errorf("微信预支付返回 HTTP %d", resp.status)
	}
	if err := w.verifySignature(ctx, resp.headers, resp.body); err != nil {
		return PrepayReply{}, err
	}
	var reply struct {
		PrepayID string `json:"prepay_id"`
	}
	if err := json.Unmarshal(resp.body, &reply); err != nil || reply.PrepayID == "" ||
		len(reply.PrepayID) > 128 || strings.ContainsAny(reply.PrepayID, "\r\n") {
		return PrepayReply{}, errors.New("微信预支付编号无效")
	}
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	nonceStr, err := randomHex16()
	if err != nil {
		return PrepayReply{}, err
	}
	pkg := "prepay_id=" + reply.PrepayID
	msg := fmt.Sprintf("%s\n%s\n%s\n%s\n", w.appID, ts, nonceStr, pkg)
	paySign, err := signSHA256RSA(w.privKey, []byte(msg))
	if err != nil {
		return PrepayReply{}, err
	}
	return PrepayReply{
		Provider:  "wechat_direct",
		PrepayID:  reply.PrepayID,
		AppID:     w.appID,
		TimeStamp: ts,
		NonceStr:  nonceStr,
		Package:   pkg,
		SignType:  "RSA",
		PaySign:   paySign,
	}, nil
}

// VerifyPayment 验签并解密微信支付成功回调通知，校验商户号、应用 ID 与币种。
func (w *WechatClient) VerifyPayment(ctx context.Context, headers http.Header, body []byte) (VerifiedPayment, error) {
	if err := w.verifySignature(ctx, headers, body); err != nil {
		return VerifiedPayment{}, err
	}
	var env struct {
		ID        string            `json:"id"`
		EventType string            `json:"event_type"`
		Resource  encryptedResource `json:"resource"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return VerifiedPayment{}, errors.New("微信支付通知格式无效")
	}
	if env.EventType != "TRANSACTION.SUCCESS" {
		return VerifiedPayment{}, errors.New("微信支付通知并非交易成功")
	}
	plain, err := w.decryptResource(env.Resource)
	if err != nil {
		return VerifiedPayment{}, err
	}
	var txn wechatTransactionEntity
	if err := json.Unmarshal(plain, &txn); err != nil {
		return VerifiedPayment{}, errors.New("微信到账报文格式无效")
	}
	return w.verifiedTransaction(txn, env.ID)
}

type wechatTransactionEntity struct {
	MchID         string    `json:"mchid"`
	AppID         string    `json:"appid"`
	OutTradeNo    string    `json:"out_trade_no"`
	TransactionID string    `json:"transaction_id"`
	TradeState    string    `json:"trade_state"`
	TradeType     string    `json:"trade_type"`
	SuccessTime   time.Time `json:"success_time"`
	Payer         struct {
		OpenID string `json:"openid"`
	} `json:"payer"`
	Amount struct {
		Total    int64  `json:"total"`
		Currency string `json:"currency"`
	} `json:"amount"`
}

func (w *WechatClient) verifiedTransaction(txn wechatTransactionEntity, notifyID string) (VerifiedPayment, error) {
	if txn.TradeState != "SUCCESS" || txn.TradeType != "JSAPI" ||
		txn.MchID != w.mchid || txn.AppID != w.appID || txn.Amount.Currency != "CNY" || txn.Amount.Total <= 0 || txn.Payer.OpenID == "" || txn.TransactionID == "" || txn.SuccessTime.IsZero() {
		return VerifiedPayment{}, errors.New("微信到账状态、币种或商户身份不一致")
	}
	return VerifiedPayment{
		Provider:    "wechat_direct",
		Merchant:    txn.MchID,
		App:         txn.AppID,
		OrderNo:     txn.OutTradeNo,
		Transaction: txn.TransactionID,
		OpenID:      txn.Payer.OpenID,
		Cents:       txn.Amount.Total,
		At:          txn.SuccessTime.UTC(),
		NotifyID:    notifyID,
	}, nil
}

// QueryPayment 读取商户订单的签名响应。只有明确终结的未付款交易可结束查单。
func (w *WechatClient) QueryPayment(ctx context.Context, orderNo string) (PaymentQueryReply, error) {
	if !validWechatOrderNo(orderNo) {
		return PaymentQueryReply{}, errors.New("微信商户订单号无效")
	}
	resp, err := w.doSignedRequest(ctx, http.MethodGet, []string{"v3", "pay", "transactions", "out-trade-no", orderNo}, nil, url.Values{"mchid": {w.mchid}})
	if err != nil {
		return PaymentQueryReply{}, err
	}
	if resp.status != http.StatusOK {
		return PaymentQueryReply{}, fmt.Errorf("微信查单返回 HTTP %d", resp.status)
	}
	if err := w.verifySignature(ctx, resp.headers, resp.body); err != nil {
		return PaymentQueryReply{}, err
	}
	var txn wechatTransactionEntity
	if err := json.Unmarshal(resp.body, &txn); err != nil || txn.OutTradeNo != orderNo || txn.MchID != w.mchid || txn.AppID != w.appID {
		return PaymentQueryReply{}, errors.New("微信查单身份与请求不一致")
	}
	switch txn.TradeState {
	case "SUCCESS":
		v, err := w.verifiedTransaction(txn, "")
		if err != nil {
			return PaymentQueryReply{}, err
		}
		return PaymentQueryReply{Payment: &v}, nil
	case "NOTPAY", "USERPAYING":
		return PaymentQueryReply{}, nil
	case "CLOSED", "REVOKED", "PAYERROR":
		return PaymentQueryReply{FinalUnpaid: true}, nil
	default:
		return PaymentQueryReply{}, errors.New("微信交易状态需要核查")
	}
}

// QueryRefund 按商户退款单号查询微信退款单；明确返回 RESOURCE_NOT_EXISTS 时返回 (nil, nil)。
func (w *WechatClient) QueryRefund(ctx context.Context, req RefundRequest) (*RefundReceipt, error) {
	resp, err := w.doSignedRequest(ctx, http.MethodGet, []string{"v3", "refund", "domestic", "refunds", req.RefundNo}, nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.status == http.StatusNotFound {
		if hasWechatSignatureHeaders(resp.headers) {
			if err := w.verifySignature(ctx, resp.headers, resp.body); err != nil {
				return nil, err
			}
		}
		var fail struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(resp.body, &fail) == nil && fail.Code == "RESOURCE_NOT_EXISTS" {
			return nil, nil
		}
	}
	rec, err := w.decodeRefundReceipt(ctx, resp)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// CreateRefund 向微信发起国内退款请求。
func (w *WechatClient) CreateRefund(ctx context.Context, req RefundRequest) (RefundReceipt, error) {
	if req.TransactionID == "" || strings.HasPrefix(req.TransactionID, "SIM") ||
		req.RefundNo == "" || req.TotalCents <= 0 || req.RefundCents < 1 || req.RefundCents > req.TotalCents {
		return RefundReceipt{}, errors.New("微信拒绝无效或模拟退款")
	}
	bodyBytes, err := json.Marshal(map[string]any{
		"transaction_id": req.TransactionID,
		"out_refund_no":  req.RefundNo,
		"amount": map[string]any{
			"total":    req.TotalCents,
			"refund":   req.RefundCents,
			"currency": "CNY",
		},
	})
	if err != nil {
		return RefundReceipt{}, err
	}
	resp, err := w.doSignedRequest(ctx, http.MethodPost, []string{"v3", "refund", "domestic", "refunds"}, bodyBytes, nil)
	if err != nil {
		return RefundReceipt{}, err
	}
	return w.decodeRefundReceipt(ctx, resp)
}

func (w *WechatClient) decodeRefundReceipt(ctx context.Context, resp wechatHTTPReply) (RefundReceipt, error) {
	if resp.status < 200 || resp.status >= 300 {
		return RefundReceipt{}, fmt.Errorf("微信退款响应 HTTP %d", resp.status)
	}
	if err := w.verifySignature(ctx, resp.headers, resp.body); err != nil {
		return RefundReceipt{}, err
	}
	var reply struct {
		OutRefundNo   string     `json:"out_refund_no"`
		OutTradeNo    string     `json:"out_trade_no"`
		TransactionID string     `json:"transaction_id"`
		RefundID      string     `json:"refund_id"`
		Status        string     `json:"status"`
		SuccessTime   *time.Time `json:"success_time"`
		Amount        struct {
			Total    int64  `json:"total"`
			Refund   int64  `json:"refund"`
			Currency string `json:"currency"`
		} `json:"amount"`
	}
	if err := json.Unmarshal(resp.body, &reply); err != nil {
		return RefundReceipt{}, errors.New("微信退款响应字段不完整")
	}
	if reply.Amount.Currency != "CNY" {
		return RefundReceipt{}, errors.New("微信退款币种不一致")
	}
	var successAt *time.Time
	if reply.SuccessTime != nil {
		t := reply.SuccessTime.UTC()
		successAt = &t
	}
	return RefundReceipt{
		Original: RefundRequest{
			RefundNo:        reply.OutRefundNo,
			TransactionID:   reply.TransactionID,
			MerchantOrderNo: reply.OutTradeNo,
			TotalCents:      reply.Amount.Total,
			RefundCents:     reply.Amount.Refund,
		},
		RefundID:  reply.RefundID,
		Status:    reply.Status,
		SuccessAt: successAt,
	}, nil
}

type wechatHTTPReply struct {
	status  int
	headers http.Header
	body    []byte
}

func (w *WechatClient) doSignedRequest(ctx context.Context, method string, segments []string, body []byte, query url.Values) (wechatHTTPReply, error) {
	w.mu.RLock()
	var bestSerial string
	var bestExp time.Time
	now := time.Now().UTC()
	for serial, cert := range w.certs {
		if cert.active(now) && cert.expires.After(bestExp) {
			bestSerial = serial
			bestExp = cert.expires
		}
	}
	w.mu.RUnlock()
	return w.sendHTTP(ctx, method, segments, body, bestSerial, query)
}

func (w *WechatClient) sendHTTP(ctx context.Context, method string, segments []string, body []byte, acceptSerial string, query url.Values) (wechatHTTPReply, error) {
	u := *w.origin
	u.RawQuery = query.Encode()
	escaped := make([]string, len(segments))
	for i, seg := range segments {
		escaped[i] = url.PathEscape(seg)
	}
	u.RawPath = "/" + strings.Join(escaped, "/")
	u.Path = "/" + strings.Join(segments, "/")

	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	nonceStr, err := randomHex16()
	if err != nil {
		return wechatHTTPReply{}, err
	}
	signedMsg := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n", method, u.RequestURI(), ts, nonceStr, string(body))
	sig, err := signSHA256RSA(w.privKey, []byte(signedMsg))
	if err != nil {
		return wechatHTTPReply{}, err
	}
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bodyReader)
	if err != nil {
		return wechatHTTPReply{}, err
	}
	req.Header.Set("Authorization", fmt.Sprintf(
		`WECHATPAY2-SHA256-RSA2048 mchid="%s",nonce_str="%s",timestamp="%s",serial_no="%s",signature="%s"`,
		w.mchid, nonceStr, ts, w.serial, sig,
	))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "WattHarbor/go")
	if acceptSerial != "" {
		req.Header.Set("Wechatpay-Serial", acceptSerial)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := w.httpClient.Do(req)
	if err != nil {
		var uErr *url.Error
		if errors.As(err, &uErr) {
			return wechatHTTPReply{}, fmt.Errorf("微信支付请求失败: %w", uErr.Err)
		}
		return wechatHTTPReply{}, fmt.Errorf("微信支付请求失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxWechatPayload+1))
	if err != nil {
		return wechatHTTPReply{}, fmt.Errorf("读取微信支付响应失败: %w", err)
	}
	if len(payload) > maxWechatPayload {
		return wechatHTTPReply{}, errors.New("微信支付响应超长")
	}
	return wechatHTTPReply{
		status:  resp.StatusCode,
		headers: resp.Header.Clone(),
		body:    payload,
	}, nil
}

type parsedSignatureHeaders struct {
	timestamp string
	at        time.Time
	nonce     string
	serial    string
	sig       []byte
}

func hasWechatSignatureHeaders(h http.Header) bool {
	for _, k := range []string{"Wechatpay-Timestamp", "Wechatpay-Nonce", "Wechatpay-Signature"} {
		if len(h.Values(k)) > 0 {
			return true
		}
	}
	return false
}

func parseWechatSignatureHeaders(h http.Header) (parsedSignatureHeaders, error) {
	single := func(name string) (string, error) {
		vals := h.Values(name)
		if len(vals) != 1 || vals[0] == "" {
			return "", errors.New("微信签名头缺失、重复或为空")
		}
		return vals[0], nil
	}
	tsStr, err := single("Wechatpay-Timestamp")
	if err != nil {
		return parsedSignatureHeaders{}, err
	}
	epoch, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil || tsStr == "" {
		return parsedSignatureHeaders{}, errors.New("微信签名时间格式错误")
	}
	nowUnix := time.Now().UTC().Unix()
	diff := nowUnix - epoch
	if diff < 0 {
		diff = -diff
	}
	if diff > clockWindowSec {
		return parsedSignatureHeaders{}, errors.New("微信签名时间不在允许窗口内")
	}
	nonce, err := single("Wechatpay-Nonce")
	if err != nil {
		return parsedSignatureHeaders{}, err
	}
	serial, err := single("Wechatpay-Serial")
	if err != nil {
		return parsedSignatureHeaders{}, err
	}
	sigStr, err := single("Wechatpay-Signature")
	if err != nil {
		return parsedSignatureHeaders{}, err
	}
	if len(nonce) > 128 || !alphaDigits(serial) || len(sigStr) > 2048 {
		return parsedSignatureHeaders{}, errors.New("微信签名头长度或格式无效")
	}
	sigBytes, err := base64.StdEncoding.DecodeString(sigStr)
	if err != nil {
		return parsedSignatureHeaders{}, errors.New("微信签名编码无效")
	}
	return parsedSignatureHeaders{
		timestamp: tsStr,
		at:        time.Unix(epoch, 0).UTC(),
		nonce:     nonce,
		serial:    strings.ToUpper(serial),
		sig:       sigBytes,
	}, nil
}

func (w *WechatClient) verifySignature(ctx context.Context, h http.Header, body []byte) error {
	hdr, err := parseWechatSignatureHeaders(h)
	if err != nil {
		return err
	}
	w.mu.Lock()
	cert, known := w.certs[hdr.serial]
	active := known && cert.active(hdr.at)
	stale := w.updatedAt.IsZero() || time.Since(w.updatedAt) >= certRefreshEvery
	if (active && !stale) || (!w.lastRefreshAttempt.IsZero() && time.Since(w.lastRefreshAttempt) < certRetryBackoff) {
		w.mu.Unlock()
		return verifyWithCert(cert, hdr, body)
	}
	done := w.refreshDone
	if done == nil {
		done = make(chan struct{})
		w.refreshDone = done
		// 刷新服务于所有请求，单个验签取消时只停止自己的等待。
		go w.refreshShared(context.WithoutCancel(ctx), maps.Clone(w.certs), done)
	}
	w.mu.Unlock()
	if active {
		return verifyWithCert(cert, hdr, body)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return w.verifyFromCurrentCerts(hdr, body)
	}
}

func (w *WechatClient) refreshShared(ctx context.Context, previous map[string]platformCert, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, certFetchTimeout)
	defer cancel()
	var refreshErr error
	defer func() {
		if recover() != nil {
			refreshErr = errors.New("微信平台证书刷新异常终止")
		}
		w.mu.Lock()
		// 清单成功刷新后仍未收录的序列号也共用冷却期。
		w.lastRefreshAttempt = time.Now()
		w.refreshDone = nil
		close(done)
		w.mu.Unlock()
		if refreshErr != nil {
			slog.Warn("微信平台证书暂未刷新")
		}
	}()
	refreshErr = w.refreshCerts(ctx, previous)
}

func (w *WechatClient) verifyFromCurrentCerts(hdr parsedSignatureHeaders, body []byte) error {
	w.mu.RLock()
	cert := w.certs[hdr.serial]
	w.mu.RUnlock()
	return verifyWithCert(cert, hdr, body)
}

// refreshCerts 通过证书快照验签并解析响应，网络请求完成后才加锁发布新证书。
func (w *WechatClient) refreshCerts(ctx context.Context, previous map[string]platformCert) error {
	resp, err := w.sendHTTP(ctx, http.MethodGet, []string{"v3", "certificates"}, nil, "", nil)
	if err != nil {
		return err
	}
	if resp.status < 200 || resp.status >= 300 {
		return fmt.Errorf("微信平台证书请求失败，HTTP %d", resp.status)
	}
	var reply struct {
		Data []struct {
			SerialNo           string            `json:"serial_no"`
			EffectiveTime      time.Time         `json:"effective_time"`
			ExpireTime         time.Time         `json:"expire_time"`
			EncryptCertificate encryptedResource `json:"encrypt_certificate"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.body, &reply); err != nil {
		return errors.New("微信平台证书响应格式错误")
	}
	slots := make(map[string]platformCert, len(reply.Data))
	for _, item := range reply.Data {
		if !item.ExpireTime.After(item.EffectiveTime) || !alphaDigits(item.SerialNo) {
			return errors.New("微信平台证书编号或时间无效")
		}
		plain, err := w.decryptResource(item.EncryptCertificate)
		if err != nil {
			return err
		}
		pub, err := parseCertRSAPublicKeyPEM(plain)
		if err != nil {
			return err
		}
		upper := strings.ToUpper(item.SerialNo)
		if _, dup := slots[upper]; dup {
			return errors.New("微信平台证书编号重复")
		}
		slots[upper] = platformCert{
			pub:       pub,
			effective: item.EffectiveTime.UTC(),
			expires:   item.ExpireTime.UTC(),
		}
	}
	if hasWechatSignatureHeaders(resp.headers) {
		sigHdr, err := parseWechatSignatureHeaders(resp.headers)
		if err != nil {
			return err
		}
		if _, ok := slots[sigHdr.serial]; ok {
			if err := verifyWithSlots(slots, sigHdr, resp.body); err != nil {
				return err
			}
		} else if err := verifyWithSlots(previous, sigHdr, resp.body); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	hasActive := false
	for _, c := range slots {
		if c.active(now) {
			hasActive = true
			break
		}
	}
	if !hasActive {
		return errors.New("微信平台暂无有效证书")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for serial, old := range w.certs {
		if _, exists := slots[serial]; !exists && old.expires.After(now) {
			slots[serial] = old
		}
	}
	w.certs = slots
	w.updatedAt = time.Now()
	w.lastRefreshAttempt = w.updatedAt
	return nil
}

func verifyWithSlots(slots map[string]platformCert, hdr parsedSignatureHeaders, body []byte) error {
	return verifyWithCert(slots[hdr.serial], hdr, body)
}

func verifyWithCert(cert platformCert, hdr parsedSignatureHeaders, body []byte) error {
	if cert.pub == nil || !cert.active(hdr.at) {
		return errors.New("微信签名平台证书无效或过期")
	}
	var msg bytes.Buffer
	msg.Grow(len(hdr.timestamp) + len(hdr.nonce) + len(body) + 3)
	msg.WriteString(hdr.timestamp)
	msg.WriteByte('\n')
	msg.WriteString(hdr.nonce)
	msg.WriteByte('\n')
	msg.Write(body)
	msg.WriteByte('\n')
	sum := sha256.Sum256(msg.Bytes())
	if err := rsa.VerifyPKCS1v15(cert.pub, crypto.SHA256, sum[:], hdr.sig); err != nil {
		return errors.New("微信支付响应验签失败")
	}
	return nil
}

func (w *WechatClient) decryptResource(res encryptedResource) ([]byte, error) {
	if res.Algorithm != "AEAD_AES_256_GCM" {
		return nil, errors.New("微信通知使用了未知加密算法")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(res.Ciphertext)
	if err != nil {
		return nil, errors.New("微信加密报文编码无效")
	}
	nonce := []byte(res.Nonce)
	if len(nonce) != w.aead.NonceSize() {
		return nil, errors.New("微信加密报文的 nonce 长度错误")
	}
	plain, err := w.aead.Open(nil, nonce, ciphertext, []byte(res.AssociatedData))
	if err != nil {
		return nil, errors.New("微信加密报文校验失败")
	}
	return plain, nil
}

func parseRSAPrivateKeyPEM(pemData []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, errors.New("无法读取微信商户私钥")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := key.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("微信商户私钥须为 RSA")
		}
		return rsaKey, nil
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	return nil, errors.New("微信商户私钥无效")
}

func parseCertRSAPublicKeyPEM(pemData []byte) (*rsa.PublicKey, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, errors.New("微信平台证书无效")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errors.New("微信平台证书无法解析")
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("微信平台证书须包含 RSA 公钥")
	}
	return pub, nil
}

func signSHA256RSA(priv *rsa.PrivateKey, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("微信支付签名失败")
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

func randomHex16() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", errors.New("微信支付请求随机数不可用")
	}
	return hex.EncodeToString(buf[:]), nil
}

func alphaDigits(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')) {
			return false
		}
	}
	return true
}

func validWechatOrderNo(s string) bool {
	if len(s) < 6 || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
			b == '_' || b == '-' || b == '|' || b == '*') {
			return false
		}
	}
	return true
}
