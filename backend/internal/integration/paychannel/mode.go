// Package paychannel 实现微信支付 API v3 与本地模拟支付渠道，隔离报文验签加解密与下游资金账本。
package paychannel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Mode 区分关闭、本地模拟与微信直连支付渠道模式。
type Mode string

const (
	ModeDisabled     Mode = "disabled"
	ModeSimulation   Mode = "simulation"
	ModeWechatDirect Mode = "wechat_direct"
)

// RefundRequest 描述渠道退款领取后固定提交给渠道的标识与金额（人民币分）。
type RefundRequest struct {
	RefundNo        string
	MerchantOrderNo string
	TransactionID   string
	TotalCents      int64
	RefundCents     int64
}

// RefundReceipt 描述渠道返回或对账查询到的退款回执。
type RefundReceipt struct {
	Original  RefundRequest
	RefundID  string
	Status    string
	SuccessAt *time.Time
}

// VerifiedPayment 仅在完成渠道验签和字段核对后构造；模拟模式则基于已存支付意图构造。
type VerifiedPayment struct {
	Provider    string
	Merchant    string
	App         string
	OrderNo     string
	Transaction string
	OpenID      string
	Cents       int64
	At          time.Time
	// NotifyID 是微信通知 ID，仅用于日志和审计；模拟支付时为空。
	NotifyID string
}

// PrepayRequest 描述请求渠道预支付所需的已持久化单号、应付分值与过期时间。
type PrepayRequest struct {
	OrderNo   string
	OpenID    string
	Cents     int64
	ExpiresAt time.Time
}

// PrepayReply 保持与小程序前端及历史预付表兼容的小驼峰 + prepay_id 混合 JSON 字段名。
type PrepayReply struct {
	Provider  string `json:"provider"`
	PrepayID  string `json:"prepay_id"`
	AppID     string `json:"appId"`
	TimeStamp string `json:"timeStamp"`
	NonceStr  string `json:"nonceStr"`
	Package   string `json:"package"`
	SignType  string `json:"signType"`
	PaySign   string `json:"paySign"`
}

// Provider 封装启用的支付渠道实例（simulation 或 wechat_direct）。
type Provider struct {
	mode   Mode
	wechat *WechatClient
}

// OpenProvider 根据运行模式初始化支付渠道；disabled 返回 nil Provider。
func OpenProvider(ctx context.Context, mode Mode, appID string, cfg WechatConfig) (*Provider, error) {
	switch mode {
	case ModeDisabled, "":
		return nil, nil
	case ModeSimulation:
		return &Provider{mode: ModeSimulation}, nil
	case ModeWechatDirect:
		wc, err := OpenWechat(ctx, appID, cfg)
		if err != nil {
			return nil, err
		}
		return &Provider{mode: ModeWechatDirect, wechat: wc}, nil
	default:
		return nil, fmt.Errorf("未知支付渠道模式: %s", mode)
	}
}

// NewWechatProviderForTest 使用预构造的微信客户端构建 Provider（供测试使用）。
func NewWechatProviderForTest(wc *WechatClient) *Provider {
	return &Provider{mode: ModeWechatDirect, wechat: wc}
}

// Name 返回渠道名称（simulation 或 wechat_direct）。
func (p *Provider) Name() string {
	if p == nil {
		return ""
	}
	if p.mode == ModeWechatDirect {
		return "wechat_direct"
	}
	return "simulation"
}

// IsSimulation 判断是否为本地模拟支付渠道。
func (p *Provider) IsSimulation() bool {
	return p != nil && p.mode == ModeSimulation
}

// IsWechatDirect 判断是否为微信直连支付渠道。
func (p *Provider) IsWechatDirect() bool {
	return p != nil && p.mode == ModeWechatDirect
}

// Prepay 发起渠道预支付并生成小程序调起参数。
func (p *Provider) Prepay(ctx context.Context, req PrepayRequest) (PrepayReply, error) {
	if p == nil {
		return PrepayReply{}, errors.New("支付渠道未配置")
	}
	if p.mode == ModeWechatDirect {
		return p.wechat.Prepay(ctx, req)
	}
	if !validSimOrderNo(req.OrderNo) || req.OpenID == "" || req.Cents <= 0 {
		return PrepayReply{}, errors.New("模拟预支付参数无效")
	}
	return PrepayReply{
		Provider: "simulation",
		PrepayID: "SIM" + req.OrderNo,
	}, nil
}

func validSimOrderNo(orderNo string) bool {
	if rest, ok := strings.CutPrefix(orderNo, "PAY"); ok {
		if rest == "" {
			return false
		}
		for i := 0; i < len(rest); i++ {
			b := rest[i]
			if !((b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')) {
				return false
			}
		}
		return true
	}
	if rest, ok := strings.CutPrefix(orderNo, "P"); ok {
		if len(rest) < 5 || len(rest) > 19 || rest[0] == '0' {
			return false
		}
		for i := 0; i < len(rest); i++ {
			if rest[i] < '0' || rest[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

// VerifyPayment 验签并解密微信支付结果通知；模拟渠道不接受回调通知。
func (p *Provider) VerifyPayment(ctx context.Context, headers http.Header, body []byte) (VerifiedPayment, error) {
	if p == nil || p.mode != ModeWechatDirect {
		return VerifiedPayment{}, errors.New("当前支付渠道不接受微信通知")
	}
	return p.wechat.VerifyPayment(ctx, headers, body)
}

// PaymentQueryReply 表示已验签的渠道查单结果。未付款且未终结时两个字段均为零值。
type PaymentQueryReply struct {
	Payment     *VerifiedPayment
	FinalUnpaid bool
}

// QueryPayment 仅在微信直连模式向商户接口查单。
func (p *Provider) QueryPayment(ctx context.Context, orderNo string) (PaymentQueryReply, error) {
	if !p.IsWechatDirect() {
		return PaymentQueryReply{}, errors.New("当前渠道不支持微信查单")
	}
	return p.wechat.QueryPayment(ctx, orderNo)
}

// QueryRefund 查询渠道退款单状态；仅确认不存在时返回 (nil, nil)，其余错误保持在途等待对账。
func (p *Provider) QueryRefund(ctx context.Context, req RefundRequest) (*RefundReceipt, error) {
	if p == nil || p.mode == ModeSimulation {
		return nil, nil
	}
	return p.wechat.QueryRefund(ctx, req)
}

// CreateRefund 向支付渠道提交退款申请。
func (p *Provider) CreateRefund(ctx context.Context, req RefundRequest) (RefundReceipt, error) {
	if p == nil {
		return RefundReceipt{}, errors.New("支付渠道未配置")
	}
	if p.mode == ModeSimulation {
		if req.RefundNo == "" || !strings.HasPrefix(req.TransactionID, "SIM") ||
			req.TotalCents <= 0 || req.RefundCents < 1 || req.RefundCents > req.TotalCents {
			return RefundReceipt{}, errors.New("模拟渠道拒绝无效或真实渠道退款")
		}
		now := time.Now().UTC()
		return RefundReceipt{
			Original:  req,
			RefundID:  "SIMRF" + req.RefundNo,
			Status:    "SUCCESS",
			SuccessAt: &now,
		}, nil
	}
	return p.wechat.CreateRefund(ctx, req)
}
