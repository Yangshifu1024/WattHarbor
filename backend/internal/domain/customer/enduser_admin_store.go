package customer

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"go.laravel.com/db"

	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

// EndUserReply 为后台终端用户列表/详情行；用户编号以十进制字符串输出，
// 钱包余额与订单汇总来自 wallet_account、charge_order（金额单位分），时间为 UTC。
type EndUserReply struct {
	ID           string     `json:"id"`
	OpenID       string     `json:"openid"`
	UnionID      *string    `json:"union_id"`
	Nickname     *string    `json:"nickname"`
	AvatarURL    *string    `json:"avatar_url"`
	Gender       string     `json:"gender"`
	Status       string     `json:"status"`
	FirstSeenAt  time.Time  `json:"first_seen_at"`
	LastLoginAt  *time.Time `json:"last_login_at"`
	InviterID    *string    `json:"inviter_id"`
	CreatedAt    time.Time  `json:"created_at"`
	Phone        string     `json:"phone"`
	PhoneBound   bool       `json:"phone_bound"`
	BalanceCents int64      `json:"balance_cents"`
	FrozenCents  int64      `json:"frozen_cents"`
	OrderCount   int64      `json:"order_count"`
	TotalCents   int64      `json:"total_cents"`
	LastOrderAt  *time.Time `json:"last_order_at"`
}

// EndUserOrderReply 为用户详情中的最近充电订单；站点来自支付意图，可能为空。
type EndUserOrderReply struct {
	OrderID       uint64     `json:"order_id"`
	OrderNo       string     `json:"order_no"`
	DeviceID      string     `json:"device_id"`
	StationID     *uint64    `json:"station_id"`
	BusinessState string     `json:"business_status"`
	PaymentStatus string     `json:"payment_status"`
	TotalCents    *int64     `json:"total_cents"`
	CreatedAt     time.Time  `json:"created_at"`
	StartedAt     *time.Time `json:"started_at"`
}

// EndUserDetailReply 为后台终端用户详情；钱包状态读取失败或无钱包时为空串。
type EndUserDetailReply struct {
	EndUserReply
	WalletStatus  string              `json:"wallet_status"`
	RecentOrders  []EndUserOrderReply `json:"recent_orders"`
	CouponGranted int64               `json:"coupon_granted"`
	CouponUnused  int64               `json:"coupon_unused"`
	FaultReports  int64               `json:"fault_reports"`
}

// PaymentOrderReply 为用户钱包充值支付单；金额单位分，用户编号为十进制字符串，时间为 UTC。
type PaymentOrderReply struct {
	PaymentOrderID    uint64     `json:"payment_order_id"`
	OutTradeNo        string     `json:"out_trade_no"`
	UserID            string     `json:"user_id"`
	BizType           string     `json:"biz_type"`
	Channel           string     `json:"channel"`
	AmountCents       int64      `json:"amount_cents"`
	DiscountCents     int64      `json:"discount_cents"`
	CashAmountCents   int64      `json:"cash_amount_cents"`
	ChannelTradeNo    string     `json:"channel_trade_no"`
	ChannelRefundedAt *time.Time `json:"channel_refunded_at"`
	Status            string     `json:"status"`
	PaidAt            *time.Time `json:"paid_at"`
	CreatedAt         time.Time  `json:"created_at"`
}

type endUserEntity struct {
	ID          uint64     `db:"id"`
	OpenID      []byte     `db:"openid"`
	UnionID     []byte     `db:"unionid"`
	Nickname    *string    `db:"nickname"`
	AvatarURL   *string    `db:"avatar_url"`
	Phone       *string    `db:"phone"`
	Gender      string     `db:"gender"`
	Status      string     `db:"status"`
	FirstSeenAt time.Time  `db:"first_seen_at"`
	LastLoginAt *time.Time `db:"last_login_at"`
	InviterID   *int64     `db:"inviter_id"`
	CreatedAt   time.Time  `db:"created_at"`
}

func (endUserEntity) TableName() string { return "user" }

func (u endUserEntity) toReply() EndUserReply {
	reply := EndUserReply{
		ID:          strconv.FormatUint(u.ID, 10),
		OpenID:      string(u.OpenID),
		Nickname:    u.Nickname,
		AvatarURL:   u.AvatarURL,
		Gender:      u.Gender,
		Status:      u.Status,
		FirstSeenAt: u.FirstSeenAt.UTC(),
		CreatedAt:   u.CreatedAt.UTC(),
	}
	if u.Phone != nil {
		reply.Phone = *u.Phone
		reply.PhoneBound = *u.Phone != ""
	}
	if len(u.UnionID) > 0 {
		v := string(u.UnionID)
		reply.UnionID = &v
	}
	if u.LastLoginAt != nil {
		t := u.LastLoginAt.UTC()
		reply.LastLoginAt = &t
	}
	if u.InviterID != nil {
		v := strconv.FormatInt(*u.InviterID, 10)
		reply.InviterID = &v
	}
	return reply
}

type walletSummaryEntity struct {
	UserID       uint64 `db:"user_id"`
	BalanceCents int64  `db:"balance_cents"`
	FrozenCents  int64  `db:"frozen_cents"`
}

func (walletSummaryEntity) TableName() string { return "wallet_account" }

type orderAggEntity struct {
	UserID        uint64    `db:"user_id"`
	OrderCount    int64     `db:"order_count"`
	TotalCentsStr string    `db:"total_cents_str"`
	LastOrderAt   time.Time `db:"last_order_at"`
}

func (orderAggEntity) TableName() string { return "charge_order" }

type endUserOrderEntity struct {
	OrderID       uint64     `db:"id"`
	OrderNo       string     `db:"order_no"`
	DeviceID      string     `db:"device_id"`
	StationID     *int64     `db:"station_id"`
	BusinessState string     `db:"business_status"`
	PaymentStatus string     `db:"payment_status"`
	TotalCents    *int64     `db:"total_cents"`
	CreatedAt     time.Time  `db:"created_at"`
	StartedAt     *time.Time `db:"started_at"`
}

func (endUserOrderEntity) TableName() string { return "charge_order" }

type endUserCountsEntity struct {
	CouponGranted int64 `db:"coupon_granted"`
	CouponUnused  int64 `db:"coupon_unused"`
	FaultReports  int64 `db:"fault_reports"`
}

func (endUserCountsEntity) TableName() string { return "coupon_grant" }

type paymentOrderEntity struct {
	PaymentOrderID    uint64     `db:"id"`
	OutTradeNo        string     `db:"out_trade_no"`
	UserID            uint64     `db:"user_id"`
	BizType           string     `db:"biz_type"`
	Channel           string     `db:"channel"`
	AmountCents       int64      `db:"amount_cents"`
	DiscountCents     int64      `db:"discount_cents"`
	CashAmountCents   int64      `db:"cash_amount_cents"`
	ChannelTradeNo    string     `db:"channel_trade_no"`
	ChannelRefundedAt *time.Time `db:"channel_refunded_at"`
	Status            string     `db:"status"`
	PaidAt            *time.Time `db:"paid_at"`
	CreatedAt         time.Time  `db:"created_at"`
}

func (paymentOrderEntity) TableName() string { return "payment_order" }

// decorateEndUsers 按用户编号批量补充钱包余额与订单汇总（IN 列表逐值绑定），原地写入 items。
func decorateEndUsers(ctx context.Context, ids []uint64, items []EndUserReply) error {
	if len(ids) == 0 {
		return nil
	}
	idxMap := make(map[uint64]int, len(ids))
	for i, id := range ids {
		idxMap[id] = i
	}

	wallets, err := db.Table("wallet_account").
		Select("user_id", "balance_cents", "frozen_cents").
		WhereNull("deleted_at").
		WhereIn("user_id", ids).
		Get[walletSummaryEntity](ctx)
	if err != nil {
		return err
	}
	for _, w := range wallets {
		if idx, ok := idxMap[w.UserID]; ok {
			items[idx].BalanceCents = w.BalanceCents
			items[idx].FrozenCents = w.FrozenCents
		}
	}

	orders, err := db.Table("charge_order").
		Select("user_id").
		SelectRaw("COUNT(*) AS order_count").
		SelectRaw("CAST(COALESCE(SUM(total_cents), 0) AS CHAR) AS total_cents_str").
		SelectRaw("MAX(created_at) AS last_order_at").
		WhereNull("deleted_at").
		WhereIn("user_id", ids).
		GroupBy("user_id").
		Get[orderAggEntity](ctx)
	if err != nil {
		return err
	}
	for _, o := range orders {
		if idx, ok := idxMap[o.UserID]; ok {
			tot, err := strconv.ParseInt(o.TotalCentsStr, 10, 64)
			if err != nil {
				return err
			}
			items[idx].OrderCount = o.OrderCount
			items[idx].TotalCents = tot
			t := o.LastOrderAt.UTC().Truncate(time.Second)
			items[idx].LastOrderAt = &t
		}
	}
	return nil
}

// ListAdminEndUsers 按状态（空串不过滤）与关键词分页查询终端用户并补充钱包/订单汇总；
// 关键词为合法手机号时精确匹配手机号，否则模糊匹配昵称、openid、unionid 与手机号。
func ListAdminEndUsers(ctx context.Context, sqlDB *sql.DB, page paging.Page, status, keyword string) ([]EndUserReply, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	q := db.Table("user").WhereNull("deleted_at")
	if status != "" {
		q = q.WhereEq("status", status)
	}
	if ValidPhone(keyword) {
		q = q.WhereEq("phone", keyword)
	} else if keyword != "" {
		pat := paging.LikePattern(keyword)
		q = q.WhereGroup(func(g *db.Query) *db.Query {
			return g.WhereRaw("nickname LIKE ? ESCAPE '!'", pat).
				OrWhereRaw("openid LIKE ? ESCAPE '!'", pat).
				OrWhereRaw("unionid LIKE ? ESCAPE '!'", pat).
				OrWhereRaw("phone LIKE ? ESCAPE '!'", pat)
		})
	}

	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.Select("id", "openid", "unionid", "nickname", "avatar_url", "phone", "first_seen_at", "last_login_at", "inviter_id", "created_at").
		SelectRaw("CAST(gender AS CHAR) AS gender").
		SelectRaw("CAST(status AS CHAR) AS status").
		OrderByDesc("last_login_at").
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[endUserEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]EndUserReply, 0, len(rows))
	ids := make([]uint64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		items = append(items, row.toReply())
	}
	if err := decorateEndUsers(ctx, ids, items); err != nil {
		return nil, 0, err
	}
	return items, int64(total), nil
}

// LoadAdminEndUserDetail 读取终端用户详情、最近 20 笔充电订单与券/报修计数；
// 用户不存在或已删除时返回 sql.ErrNoRows。
func LoadAdminEndUserDetail(ctx context.Context, sqlDB *sql.DB, userID uint64) (EndUserDetailReply, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return EndUserDetailReply{}, err
		}
	}
	userRow, err := db.Table("user").
		Select("id", "openid", "unionid", "nickname", "avatar_url", "phone", "first_seen_at", "last_login_at", "inviter_id", "created_at").
		SelectRaw("CAST(gender AS CHAR) AS gender").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("id", userID).
		WhereNull("deleted_at").
		First[endUserEntity](ctx)
	if err != nil {
		return EndUserDetailReply{}, err
	}

	items := []EndUserReply{userRow.toReply()}
	if err := decorateEndUsers(ctx, []uint64{userRow.ID}, items); err != nil {
		return EndUserDetailReply{}, err
	}
	// 钱包状态缺失时按空串展示，读取错误不影响详情。
	walletStatus, err := db.Table("wallet_account").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		Limit(1).
		First[string](ctx)
	if err != nil {
		walletStatus = ""
	}

	orderRows, err := db.Table("charge_order as c").
		LeftJoin("charge_payment_intent as i", "i.charge_order_id", "=", "c.id").
		Select("c.id", "c.order_no", "c.device_id", "i.station_id", "c.total_cents", "c.created_at", "c.started_at").
		SelectRaw("CAST(c.business_status AS CHAR) AS business_status").
		SelectRaw("CAST(c.payment_status AS CHAR) AS payment_status").
		WhereEq("c.user_id", userID).
		WhereNull("c.deleted_at").
		OrderByDesc("c.id").
		Limit(20).
		Get[endUserOrderEntity](ctx)
	if err != nil {
		return EndUserDetailReply{}, err
	}

	orders := make([]EndUserOrderReply, 0, len(orderRows))
	for _, row := range orderRows {
		o := EndUserOrderReply{
			OrderID:       row.OrderID,
			OrderNo:       row.OrderNo,
			DeviceID:      row.DeviceID,
			BusinessState: row.BusinessState,
			PaymentStatus: row.PaymentStatus,
			TotalCents:    row.TotalCents,
			CreatedAt:     row.CreatedAt.UTC(),
		}
		if row.StationID != nil {
			v := uint64(*row.StationID)
			o.StationID = &v
		}
		if row.StartedAt != nil {
			t := row.StartedAt.UTC()
			o.StartedAt = &t
		}
		orders = append(orders, o)
	}

	counts, err := db.SelectOne[endUserCountsEntity](
		ctx,
		`SELECT (SELECT COUNT(*) FROM coupon_grant WHERE user_id = ? AND deleted_at IS NULL) AS coupon_granted,
		 (SELECT COUNT(*) FROM coupon_grant WHERE user_id = ? AND deleted_at IS NULL AND status = 'unused') AS coupon_unused,
		 (SELECT COUNT(*) FROM device_fault_report WHERE user_id = ? AND deleted_at IS NULL) AS fault_reports`,
		userID, userID, userID,
	)
	if err != nil {
		return EndUserDetailReply{}, err
	}
	return EndUserDetailReply{
		EndUserReply:  items[0],
		WalletStatus:  walletStatus,
		RecentOrders:  orders,
		CouponGranted: counts.CouponGranted,
		CouponUnused:  counts.CouponUnused,
		FaultReports:  counts.FaultReports,
	}, nil
}

// ListAdminRecharges 分页查询用户的钱包充值支付单（编号倒序）并返回总数；
// 用户不存在或已删除时返回 sql.ErrNoRows。
func ListAdminRecharges(ctx context.Context, sqlDB *sql.DB, userID uint64, page paging.Page) ([]PaymentOrderReply, int64, error) {
	if !mysql.HasDB(ctx) {
		var err error
		ctx, err = mysql.EnsureContext(ctx, sqlDB)
		if err != nil {
			return nil, 0, err
		}
	}
	if _, err := db.Table("user").
		Select("id").
		WhereEq("id", userID).
		WhereNull("deleted_at").
		First[uint64](ctx); err != nil {
		return nil, 0, err
	}

	q := db.Table("payment_order").
		WhereNull("deleted_at").
		WhereEq("user_id", userID).
		WhereEq("biz_type", "wallet_recharge")
	total, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.Select("id", "out_trade_no", "user_id", "amount_cents", "channel_refunded_at", "paid_at", "created_at").
		SelectRaw("CAST(biz_type AS CHAR) AS biz_type").
		SelectRaw("CAST(channel AS CHAR) AS channel").
		SelectRaw("COALESCE(discount_cents, 0) AS discount_cents").
		SelectRaw("COALESCE(cash_amount_cents, amount_cents) AS cash_amount_cents").
		SelectRaw("COALESCE(channel_trade_no, '') AS channel_trade_no").
		SelectRaw("CAST(status AS CHAR) AS status").
		OrderByDesc("id").
		Limit(int(page.Size)).
		Offset(int(page.Offset())).
		Get[paymentOrderEntity](ctx)
	if err != nil {
		return nil, 0, err
	}

	items := make([]PaymentOrderReply, 0, len(rows))
	for _, r := range rows {
		p := PaymentOrderReply{
			PaymentOrderID:  r.PaymentOrderID,
			OutTradeNo:      r.OutTradeNo,
			UserID:          strconv.FormatUint(r.UserID, 10),
			BizType:         r.BizType,
			Channel:         r.Channel,
			AmountCents:     r.AmountCents,
			DiscountCents:   r.DiscountCents,
			CashAmountCents: r.CashAmountCents,
			ChannelTradeNo:  r.ChannelTradeNo,
			Status:          r.Status,
			CreatedAt:       r.CreatedAt.UTC(),
		}
		if r.ChannelRefundedAt != nil {
			t := r.ChannelRefundedAt.UTC()
			p.ChannelRefundedAt = &t
		}
		if r.PaidAt != nil {
			t := r.PaidAt.UTC()
			p.PaidAt = &t
		}
		items = append(items, p)
	}
	return items, int64(total), nil
}
