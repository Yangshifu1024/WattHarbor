package customer

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"time"

	"wattharbor/internal/kit/paging"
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

const adminEndUserCols = `SELECT id, openid, unionid, nickname, avatar_url, phone, CAST(gender AS CHAR) AS gender,
 CAST(status AS CHAR) AS status, first_seen_at, last_login_at, inviter_id, created_at FROM ` + "`user`"

func scanEndUser(scanner interface {
	Scan(dest ...any) error
}) (uint64, EndUserReply, error) {
	var id uint64
	var openidBytes, unionBytes []byte
	var nick, avatar, phone sql.NullString
	var gender, status string
	var firstSeen, createdAt time.Time
	var lastLogin sql.NullTime
	var inviterID sql.NullInt64
	if err := scanner.Scan(
		&id, &openidBytes, &unionBytes, &nick, &avatar, &phone,
		&gender, &status, &firstSeen, &lastLogin, &inviterID, &createdAt,
	); err != nil {
		return 0, EndUserReply{}, err
	}
	u := EndUserReply{
		ID:          strconv.FormatUint(id, 10),
		OpenID:      string(openidBytes),
		Gender:      gender,
		Status:      status,
		FirstSeenAt: firstSeen.UTC(),
		CreatedAt:   createdAt.UTC(),
		Phone:       phone.String,
		PhoneBound:  phone.String != "",
	}
	if len(unionBytes) > 0 {
		v := string(unionBytes)
		u.UnionID = &v
	}
	if nick.Valid {
		v := nick.String
		u.Nickname = &v
	}
	if avatar.Valid {
		v := avatar.String
		u.AvatarURL = &v
	}
	if lastLogin.Valid {
		t := lastLogin.Time.UTC()
		u.LastLoginAt = &t
	}
	if inviterID.Valid {
		v := strconv.FormatInt(inviterID.Int64, 10)
		u.InviterID = &v
	}
	return id, u, nil
}

// decorateEndUsers 按用户编号批量补充钱包余额与订单汇总（IN 列表逐值绑定），原地写入 items。
func decorateEndUsers(ctx context.Context, db *sql.DB, ids []uint64, items []EndUserReply) error {
	if len(ids) == 0 {
		return nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	idxMap := make(map[uint64]int, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
		idxMap[id] = i
	}
	inClause := strings.Join(ph, ",")

	wRows, err := db.QueryContext(ctx, "SELECT user_id, balance_cents, frozen_cents FROM wallet_account WHERE deleted_at IS NULL AND user_id IN ("+inClause+")", args...)
	if err != nil {
		return err
	}
	defer func() { _ = wRows.Close() }()
	for wRows.Next() {
		var uid uint64
		var bal, frz int64
		if err := wRows.Scan(&uid, &bal, &frz); err != nil {
			return err
		}
		if idx, ok := idxMap[uid]; ok {
			items[idx].BalanceCents = bal
			items[idx].FrozenCents = frz
		}
	}
	if err := wRows.Err(); err != nil {
		return err
	}

	oRows, err := db.QueryContext(
		ctx,
		"SELECT user_id, COUNT(*), CAST(COALESCE(SUM(total_cents), 0) AS CHAR), MAX(created_at) FROM charge_order WHERE deleted_at IS NULL AND user_id IN ("+inClause+") GROUP BY user_id",
		args...,
	)
	if err != nil {
		return err
	}
	defer func() { _ = oRows.Close() }()
	for oRows.Next() {
		var uid uint64
		var cnt int64
		var totStr string
		var lastOrd time.Time
		if err := oRows.Scan(&uid, &cnt, &totStr, &lastOrd); err != nil {
			return err
		}
		if idx, ok := idxMap[uid]; ok {
			tot, err := strconv.ParseInt(totStr, 10, 64)
			if err != nil {
				return err
			}
			items[idx].OrderCount = cnt
			items[idx].TotalCents = tot
			t := lastOrd.UTC().Truncate(time.Second)
			items[idx].LastOrderAt = &t
		}
	}
	return oRows.Err()
}

// ListAdminEndUsers 按状态（空串不过滤）与关键词分页查询终端用户并补充钱包/订单汇总；
// 关键词为合法手机号时精确匹配手机号，否则模糊匹配昵称、openid、unionid 与手机号。
func ListAdminEndUsers(ctx context.Context, db *sql.DB, page paging.Page, status, keyword string) ([]EndUserReply, int64, error) {
	where := " WHERE deleted_at IS NULL"
	var args []any
	if status != "" {
		where += " AND status = ?"
		args = append(args, status)
	}
	if ValidPhone(keyword) {
		where += " AND phone = ?"
		args = append(args, keyword)
	} else if keyword != "" {
		pat := paging.LikePattern(keyword)
		where += " AND (nickname LIKE ? ESCAPE '!' OR openid LIKE ? ESCAPE '!' OR unionid LIKE ? ESCAPE '!' OR phone LIKE ? ESCAPE '!')"
		args = append(args, pat, pat, pat, pat)
	}

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM `user`"+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(
		ctx,
		adminEndUserCols+where+" ORDER BY last_login_at DESC, id DESC LIMIT ? OFFSET ?",
		append(slices.Clone(args), page.Size, page.Offset())...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]EndUserReply, 0)
	var ids []uint64
	for rows.Next() {
		uid, item, err := scanEndUser(rows)
		if err != nil {
			return nil, 0, err
		}
		ids = append(ids, uid)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := decorateEndUsers(ctx, db, ids, items); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// LoadAdminEndUserDetail 读取终端用户详情、最近 20 笔充电订单与券/报修计数；
// 用户不存在或已删除时返回 sql.ErrNoRows。
func LoadAdminEndUserDetail(ctx context.Context, db *sql.DB, userID uint64) (EndUserDetailReply, error) {
	uid, item, err := scanEndUser(db.QueryRowContext(ctx, adminEndUserCols+" WHERE id = ? AND deleted_at IS NULL", userID))
	if err != nil {
		return EndUserDetailReply{}, err
	}
	items := []EndUserReply{item}
	if err := decorateEndUsers(ctx, db, []uint64{uid}, items); err != nil {
		return EndUserDetailReply{}, err
	}
	var walletStatus string
	// 钱包状态缺失时按空串展示，读取错误不影响详情。
	_ = db.QueryRowContext(ctx, "SELECT CAST(status AS CHAR) FROM wallet_account WHERE user_id = ? AND deleted_at IS NULL LIMIT 1", userID).Scan(&walletStatus)

	oRows, err := db.QueryContext(
		ctx,
		`SELECT c.id, c.order_no, c.device_id, i.station_id,
		 CAST(c.business_status AS CHAR) AS business_status, CAST(c.payment_status AS CHAR) AS payment_status,
		 c.total_cents, c.created_at, c.started_at FROM charge_order c
		 LEFT JOIN charge_payment_intent i ON i.charge_order_id = c.id
		 WHERE c.user_id = ? AND c.deleted_at IS NULL ORDER BY c.id DESC LIMIT 20`,
		userID,
	)
	if err != nil {
		return EndUserDetailReply{}, err
	}
	defer func() { _ = oRows.Close() }()
	orders := make([]EndUserOrderReply, 0)
	for oRows.Next() {
		var o EndUserOrderReply
		var stID, tot sql.NullInt64
		var startAt sql.NullTime
		if err := oRows.Scan(&o.OrderID, &o.OrderNo, &o.DeviceID, &stID, &o.BusinessState, &o.PaymentStatus, &tot, &o.CreatedAt, &startAt); err != nil {
			return EndUserDetailReply{}, err
		}
		o.CreatedAt = o.CreatedAt.UTC()
		if stID.Valid {
			v := uint64(stID.Int64)
			o.StationID = &v
		}
		if tot.Valid {
			v := tot.Int64
			o.TotalCents = &v
		}
		if startAt.Valid {
			t := startAt.Time.UTC()
			o.StartedAt = &t
		}
		orders = append(orders, o)
	}
	if err := oRows.Err(); err != nil {
		return EndUserDetailReply{}, err
	}

	var granted, unused, faultsCount int64
	if err := db.QueryRowContext(
		ctx,
		`SELECT (SELECT COUNT(*) FROM coupon_grant WHERE user_id = ? AND deleted_at IS NULL),
		 (SELECT COUNT(*) FROM coupon_grant WHERE user_id = ? AND deleted_at IS NULL AND status = 'unused'),
		 (SELECT COUNT(*) FROM device_fault_report WHERE user_id = ? AND deleted_at IS NULL)`,
		userID, userID, userID,
	).Scan(&granted, &unused, &faultsCount); err != nil {
		return EndUserDetailReply{}, err
	}
	return EndUserDetailReply{
		EndUserReply:  items[0],
		WalletStatus:  walletStatus,
		RecentOrders:  orders,
		CouponGranted: granted,
		CouponUnused:  unused,
		FaultReports:  faultsCount,
	}, nil
}

// ListAdminRecharges 分页查询用户的钱包充值支付单（编号倒序）并返回总数；
// 用户不存在或已删除时返回 sql.ErrNoRows。
func ListAdminRecharges(ctx context.Context, db *sql.DB, userID uint64, page paging.Page) ([]PaymentOrderReply, int64, error) {
	var hit uint64
	if err := db.QueryRowContext(ctx, "SELECT id FROM `user` WHERE id = ? AND deleted_at IS NULL", userID).Scan(&hit); err != nil {
		return nil, 0, err
	}

	var total int64
	if err := db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM payment_order WHERE deleted_at IS NULL AND user_id = ? AND biz_type = 'wallet_recharge'",
		userID,
	).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.QueryContext(
		ctx,
		`SELECT id, out_trade_no, user_id, CAST(biz_type AS CHAR) AS biz_type, CAST(channel AS CHAR) AS channel,
		 amount_cents, COALESCE(discount_cents, 0) AS discount_cents, COALESCE(cash_amount_cents, amount_cents) AS cash_amount_cents,
		 COALESCE(channel_trade_no, '') AS channel_trade_no, channel_refunded_at, CAST(status AS CHAR) AS status,
		 paid_at, created_at FROM payment_order
		 WHERE deleted_at IS NULL AND user_id = ? AND biz_type = 'wallet_recharge'
		 ORDER BY id DESC LIMIT ? OFFSET ?`,
		userID, page.Size, page.Offset(),
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]PaymentOrderReply, 0)
	for rows.Next() {
		var p PaymentOrderReply
		var uid uint64
		var refAt, paidAt sql.NullTime
		if err := rows.Scan(
			&p.PaymentOrderID, &p.OutTradeNo, &uid, &p.BizType, &p.Channel,
			&p.AmountCents, &p.DiscountCents, &p.CashAmountCents, &p.ChannelTradeNo,
			&refAt, &p.Status, &paidAt, &p.CreatedAt,
		); err != nil {
			return nil, 0, err
		}
		p.UserID = strconv.FormatUint(uid, 10)
		p.CreatedAt = p.CreatedAt.UTC()
		if refAt.Valid {
			t := refAt.Time.UTC()
			p.ChannelRefundedAt = &t
		}
		if paidAt.Valid {
			t := paidAt.Time.UTC()
			p.PaidAt = &t
		}
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}
