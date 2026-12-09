// Package payment 提供扫码充电预支付下单、钱包充值下单、优惠券报价/预占/核销/退回，
// 以及已验签支付回调的幂等到账与管理员支付单查询。
package payment

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"wattharbor/internal/kit/dbtime"
	"wattharbor/internal/platform/mysql"
)

var (
	// ErrCouponHold 表示优惠券状态或使用门槛不允许当前下单预占。
	ErrCouponHold = errors.New("优惠券不可用")
	// ErrRestoreConflict 表示退回已核销优惠券时状态或绑定记录不一致。
	ErrRestoreConflict = errors.New("退款退券状态冲突")
)

// HoldErr 携带面向用户的中文优惠券不可用提示文案。
type HoldErr struct {
	Reason string
}

func (e *HoldErr) Error() string { return e.Reason }

// Redemption 描述支付成功且已生成充电订单后的核销入参（金额单位：分）。
type Redemption struct {
	GrantID  uint64
	UserID   uint64
	Payment  uint64
	IntentID string
	Total    int64
	Discount int64
	OrderNo  string
}

// QuotedCoupon 描述扫码报价下发单张优惠券的试算折扣及可用性理由。
type QuotedCoupon struct {
	GrantID       uint64 `json:"grant_id"`
	Name          string `json:"name"`
	DiscountType  string `json:"discount_type"`
	DiscountCents int64  `json:"discount_cents"`
	PayableCents  int64  `json:"payable_cents"`
	Usable        bool   `json:"usable"`
	Reason        string `json:"reason"`
}

type couponTemplate struct {
	kind      string
	fixed     sql.NullInt64
	percentBP sql.NullInt64
	threshold int64
}

type lockedGrant struct {
	couponID       uint64
	status         string
	unexpired      bool
	reservedIntent sql.NullString
	usedByPayment  sql.NullInt64
	template       couponTemplate
}

// PayableCents 按标价减去折扣得到实付现金（至少保留 1 分钱）。
func PayableCents(total, discount int64) (int64, bool) {
	if discount < 0 || total <= discount {
		return 0, false
	}
	return total - discount, true
}

// DiscountCents 按券型与最低门槛计算可抵扣金额（分），百分比券按四舍五入保留至少 1 分实付。
func DiscountCents(total int64, kind string, fixed, percentBP *int64, threshold int64) (int64, string) {
	if total < 1 || threshold < 0 {
		return 0, "优惠券参数无效"
	}
	if threshold > total {
		return 0, "未达到优惠券最低消费"
	}
	var discount int64
	switch kind {
	case "amount":
		if fixed == nil || *fixed <= 0 {
			return 0, "优惠券参数无效"
		}
		discount = min(*fixed, total-1)
	case "percentage":
		if percentBP == nil || *percentBP < 1 || *percentBP >= 10_000 {
			return 0, "优惠券参数无效"
		}
		// keep = round_half_up(total * rate / 10000), clamped to [1, total]
		keep := (total*(*percentBP) + 5_000) / 10_000
		if keep < 1 {
			keep = 1
		} else if keep > total {
			keep = total
		}
		discount = total - keep
	case "time_free":
		return 0, "免时长券暂不能在下单时抵扣现金"
	default:
		return 0, "优惠券参数无效"
	}
	if discount <= 0 {
		return 0, "优惠后没有可抵扣金额"
	}
	return discount, ""
}

func judgeCoupon(total int64, status string, unexpired bool, tpl couponTemplate) (bool, int64, string) {
	if !unexpired || status == "expired" {
		return false, 0, "优惠券已过期"
	}
	if status == "used" {
		return false, 0, "优惠券已使用"
	}
	if status == "reserved" {
		return false, 0, "该券已预占在未完成的支付中"
	}
	if status != "unused" {
		return false, 0, "优惠券不可用"
	}
	var fixedPtr, bpPtr *int64
	if tpl.fixed.Valid {
		v := tpl.fixed.Int64
		fixedPtr = &v
	}
	if tpl.percentBP.Valid {
		v := tpl.percentBP.Int64
		bpPtr = &v
	}
	discount, reason := DiscountCents(total, tpl.kind, fixedPtr, bpPtr, tpl.threshold)
	if reason != "" {
		return false, 0, reason
	}
	return true, discount, ""
}

// ReleaseExpired 在锁序（支付意图 -> 优惠券模板 -> 发放记录）下将已过期的预占交还为可用状态。
func ReleaseExpired(ctx context.Context, tx *sql.Tx, userID uint64, portCode string) error {
	query := "SELECT intent_id FROM charge_payment_intent WHERE status = 'initiated' AND expires_at <= UTC_TIMESTAMP(3) AND (user_id = ?"
	args := []any{userID}
	if portCode != "" {
		query += " OR port_code = ?"
		args = append(args, portCode)
	}
	query += ") ORDER BY intent_id"

	var ids []string
	if err := func() error {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	}(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	ph := make([]string, len(ids))
	iArgs := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		iArgs[i] = id
	}
	expiredSet := make(map[string]struct{})
	var expiredIDs []string
	grantSet := make(map[uint64]struct{})
	var grantIDs []uint64
	if err := func() error {
		lRows, err := tx.QueryContext(
			ctx,
			`SELECT intent_id, coupon_grant_id, CAST(status AS CHAR) AS status,
			 CAST((expires_at <= UTC_TIMESTAMP(3)) AS SIGNED) AS expired
			 FROM charge_payment_intent WHERE intent_id IN (`+strings.Join(ph, ",")+") ORDER BY intent_id FOR UPDATE",
			iArgs...,
		)
		if err != nil {
			return err
		}
		defer func() { _ = lRows.Close() }()
		for lRows.Next() {
			var iid, st string
			var gid sql.NullInt64
			var exp int64
			if err := lRows.Scan(&iid, &gid, &st, &exp); err != nil {
				return err
			}
			if st == "initiated" && exp == 1 {
				expiredSet[iid] = struct{}{}
				expiredIDs = append(expiredIDs, iid)
				if gid.Valid && gid.Int64 > 0 {
					g := uint64(gid.Int64)
					if _, seen := grantSet[g]; !seen {
						grantSet[g] = struct{}{}
						grantIDs = append(grantIDs, g)
					}
				}
			}
		}
		return lRows.Err()
	}(); err != nil {
		return err
	}
	if len(expiredIDs) == 0 {
		return nil
	}

	slices.Sort(grantIDs)
	if len(grantIDs) > 0 {
		gPH := make([]string, len(grantIDs))
		gArgs := make([]any, len(grantIDs))
		for i, g := range grantIDs {
			gPH[i] = "?"
			gArgs[i] = g
		}
		inG := strings.Join(gPH, ",")

		var tplIDs []uint64
		if err := func() error {
			tRows, err := tx.QueryContext(ctx, "SELECT DISTINCT coupon_id FROM coupon_grant WHERE id IN ("+inG+") ORDER BY coupon_id", gArgs...)
			if err != nil {
				return err
			}
			defer func() { _ = tRows.Close() }()
			for tRows.Next() {
				var cid uint64
				if err := tRows.Scan(&cid); err != nil {
					return err
				}
				tplIDs = append(tplIDs, cid)
			}
			return tRows.Err()
		}(); err != nil {
			return err
		}
		slices.Sort(tplIDs)
		if len(tplIDs) > 0 {
			cPH := make([]string, len(tplIDs))
			cArgs := make([]any, len(tplIDs))
			for i, cid := range tplIDs {
				cPH[i] = "?"
				cArgs[i] = cid
			}
			if err := func() error {
				cRows, err := tx.QueryContext(ctx, "SELECT id FROM coupon WHERE id IN ("+strings.Join(cPH, ",")+") ORDER BY id FOR UPDATE", cArgs...)
				if err != nil {
					return err
				}
				defer func() { _ = cRows.Close() }()
				for cRows.Next() {
				}
				return cRows.Err()
			}(); err != nil {
				return err
			}
		}

		type releaseTarget struct {
			id       uint64
			reserved string
		}
		var toRelease []releaseTarget
		if err := func() error {
			lgRows, err := tx.QueryContext(ctx, "SELECT id, reserved_intent_id FROM coupon_grant WHERE id IN ("+inG+") ORDER BY id FOR UPDATE", gArgs...)
			if err != nil {
				return err
			}
			defer func() { _ = lgRows.Close() }()
			for lgRows.Next() {
				var gid uint64
				var resIntent sql.NullString
				if err := lgRows.Scan(&gid, &resIntent); err != nil {
					return err
				}
				if resIntent.Valid {
					if _, match := expiredSet[resIntent.String]; match {
						toRelease = append(toRelease, releaseTarget{id: gid, reserved: resIntent.String})
					}
				}
			}
			return lgRows.Err()
		}(); err != nil {
			return err
		}
		for _, t := range toRelease {
			if _, err := tx.ExecContext(
				ctx,
				"UPDATE coupon_grant SET status = 'unused', reserved_intent_id = NULL WHERE id = ? AND status = 'reserved' AND reserved_intent_id = ?",
				t.id, t.reserved,
			); err != nil {
				return err
			}
		}
	}

	for _, eid := range expiredIDs {
		if _, err := tx.ExecContext(
			ctx,
			"UPDATE charge_payment_intent SET status = 'expired' WHERE intent_id = ? AND status = 'initiated' AND expires_at <= UTC_TIMESTAMP(3)",
			eid,
		); err != nil {
			return err
		}
	}
	return nil
}

// ListForCheckout 读取用户最多 100 张尚未使用的券，并按订单标价试算各自折扣与可用原因。
func ListForCheckout(ctx context.Context, tx *sql.Tx, userID uint64, totalCents int64) ([]QuotedCoupon, error) {
	nowParam := dbtime.FormatMySQLParam(time.Now().UTC())
	rows, err := tx.QueryContext(
		ctx,
		`SELECT g.id AS grant_id, c.name, CAST(g.status AS CHAR) AS status, g.expired_at > ? AS unexpired,
		 CAST(c.discount_type AS CHAR) AS discount_type, c.discount_value_cents,
		 CAST(c.discount_percent * 100 AS SIGNED) AS percent_bp, c.min_charge_cents
		 FROM coupon_grant g JOIN coupon c ON c.id = g.coupon_id AND c.deleted_at IS NULL AND c.status = 'active'
		 WHERE g.user_id = ? AND g.deleted_at IS NULL AND g.status IN ('unused', 'reserved')
		 AND g.expired_at > ? ORDER BY g.expired_at, g.id LIMIT 100`,
		nowParam, userID, nowParam,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	items := make([]QuotedCoupon, 0)
	for rows.Next() {
		var gid uint64
		var name, status string
		var unexpired bool
		var tpl couponTemplate
		if err := rows.Scan(&gid, &name, &status, &unexpired, &tpl.kind, &tpl.fixed, &tpl.percentBP, &tpl.threshold); err != nil {
			return nil, err
		}
		usable, discount, reason := judgeCoupon(totalCents, status, unexpired, tpl)
		payable := max(totalCents, 0)
		if usable {
			if p, ok := PayableCents(totalCents, discount); ok {
				payable = p
			}
		}
		items = append(items, QuotedCoupon{
			GrantID:       gid,
			Name:          name,
			DiscountType:  tpl.kind,
			DiscountCents: discount,
			PayableCents:  payable,
			Usable:        usable,
			Reason:        reason,
		})
	}
	return items, rows.Err()
}

// PrepareHold 在写事务中先锁模板再锁发放记录，校验并计算本单折扣（分）。
func PrepareHold(ctx context.Context, tx *sql.Tx, userID, grantID uint64, totalCents int64) (int64, error) {
	gr, err := lockGrantInner(ctx, tx, grantID, userID, true)
	if err != nil {
		return 0, err
	}
	if gr.status != "unused" || !gr.unexpired {
		return 0, &HoldErr{Reason: holdBlockReason(gr.status, gr.unexpired)}
	}
	var fixedPtr, bpPtr *int64
	if gr.template.fixed.Valid {
		v := gr.template.fixed.Int64
		fixedPtr = &v
	}
	if gr.template.percentBP.Valid {
		v := gr.template.percentBP.Int64
		bpPtr = &v
	}
	discount, reason := DiscountCents(totalCents, gr.template.kind, fixedPtr, bpPtr, gr.template.threshold)
	if reason != "" {
		return 0, &HoldErr{Reason: reason}
	}
	return discount, nil
}

func holdBlockReason(status string, unexpired bool) string {
	if !unexpired || status == "expired" {
		return "优惠券已过期"
	}
	switch status {
	case "reserved":
		return "该券已预占在未完成的支付中"
	case "used":
		return "优惠券已使用"
	default:
		return "优惠券不可用"
	}
}

// MarkReserved 将已锁定的未使用发放记录标记为预占状态，绑定到对应支付意图。
func MarkReserved(ctx context.Context, tx *sql.Tx, userID, grantID uint64, intentID string) error {
	res, err := tx.ExecContext(
		ctx,
		"UPDATE coupon_grant SET status = 'reserved', reserved_intent_id = ? WHERE id = ? AND user_id = ? AND status = 'unused' AND deleted_at IS NULL",
		intentID, grantID, userID,
	)
	if err != nil {
		return err
	}
	aff, err := res.RowsAffected()
	if err != nil || aff != 1 {
		return &HoldErr{Reason: "该券已预占在未完成的支付中"}
	}
	return nil
}

// Redeem 在支付回调确认且创建充电订单后核销预占优惠券，并支持同一支付单幂等重放检验。
func Redeem(ctx context.Context, tx *sql.Tx, r Redemption) error {
	gr, err := lockGrantInner(ctx, tx, r.GrantID, r.UserID, false)
	if err != nil {
		return ErrCouponHold
	}
	if gr.status == "used" && gr.usedByPayment.Valid && uint64(gr.usedByPayment.Int64) == r.Payment {
		return verifyExistingRedemption(ctx, tx, gr.couponID, r)
	}
	if gr.status != "reserved" || !gr.reservedIntent.Valid || gr.reservedIntent.String != r.IntentID {
		return ErrCouponHold
	}
	var fixedPtr, bpPtr *int64
	if gr.template.fixed.Valid {
		v := gr.template.fixed.Int64
		fixedPtr = &v
	}
	if gr.template.percentBP.Valid {
		v := gr.template.percentBP.Int64
		bpPtr = &v
	}
	discount, reason := DiscountCents(r.Total, gr.template.kind, fixedPtr, bpPtr, gr.template.threshold)
	if reason != "" || discount != r.Discount {
		return ErrCouponHold
	}
	if _, ok := PayableCents(r.Total, discount); !ok {
		return ErrCouponHold
	}
	nowParam := dbtime.FormatMySQLParam(time.Now().UTC())
	res, err := tx.ExecContext(
		ctx,
		`UPDATE coupon_grant SET status = 'used', reserved_intent_id = NULL, used_payment_order_id = ?, used_at = ?
		 WHERE id = ? AND user_id = ? AND status = 'reserved' AND reserved_intent_id = ?`,
		r.Payment, nowParam, r.GrantID, r.UserID, r.IntentID,
	)
	if err != nil {
		return err
	}
	aff, err := res.RowsAffected()
	if err != nil || aff != 1 {
		return ErrCouponHold
	}

	_, err = tx.ExecContext(
		ctx,
		"INSERT INTO coupon_redemption (coupon_id, user_id, biz_type, biz_id, discount_cents, order_no) VALUES (?, ?, 'charge', ?, ?, ?)",
		gr.couponID, r.UserID, r.Payment, r.Discount, r.OrderNo,
	)
	if err != nil {
		if mysql.IsUniqueViolation(err) {
			return verifyExistingRedemption(ctx, tx, gr.couponID, r)
		}
		return err
	}
	return nil
}

func verifyExistingRedemption(ctx context.Context, tx *sql.Tx, couponID uint64, r Redemption) error {
	var cID, uID uint64
	var disc int64
	var ordNo string
	err := tx.QueryRowContext(
		ctx,
		"SELECT coupon_id, user_id, discount_cents, order_no FROM coupon_redemption WHERE biz_type = 'charge' AND biz_id = ? FOR UPDATE",
		r.Payment,
	).Scan(&cID, &uID, &disc, &ordNo)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCouponHold
		}
		return err
	}
	if cID == couponID && uID == r.UserID && disc == r.Discount && ordNo == r.OrderNo {
		return nil
	}
	return ErrCouponHold
}

// ReleaseReservation 在迟到付款未创建充电单时，若券仍由当前 intent 预占则安全释放回 unused。
func ReleaseReservation(ctx context.Context, tx *sql.Tx, grantID, userID uint64, intentID string, paymentID uint64) error {
	var couponID uint64
	err := tx.QueryRowContext(
		ctx,
		"SELECT coupon_id FROM coupon_grant WHERE id = ? AND user_id = ? AND deleted_at IS NULL",
		grantID, userID,
	).Scan(&couponID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var lockedCoupon uint64
	err = tx.QueryRowContext(ctx, "SELECT id FROM coupon WHERE id = ? FOR UPDATE", couponID).Scan(&lockedCoupon)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	var st string
	var resIntent sql.NullString
	var usedBy sql.NullInt64
	err = tx.QueryRowContext(
		ctx,
		`SELECT CAST(status AS CHAR) AS status, reserved_intent_id, used_payment_order_id
		 FROM coupon_grant WHERE id = ? AND user_id = ? AND coupon_id = ? AND deleted_at IS NULL FOR UPDATE`,
		grantID, userID, couponID,
	).Scan(&st, &resIntent, &usedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if usedBy.Valid && uint64(usedBy.Int64) == paymentID {
		return ErrConflict
	}
	if st != "reserved" || !resIntent.Valid || resIntent.String != intentID {
		return nil
	}
	res, err := tx.ExecContext(
		ctx,
		"UPDATE coupon_grant SET status = 'unused', reserved_intent_id = NULL WHERE id = ? AND user_id = ? AND status = 'reserved' AND reserved_intent_id = ?",
		grantID, userID, intentID,
	)
	if err != nil {
		return err
	}
	aff, _ := res.RowsAffected()
	if aff != 1 {
		return ErrConflict
	}
	return nil
}

// RestoreFullRefund 在充电启动明确失败并退回全部实付现金时，将已核销的券退回可用并清理核销记录。
func RestoreFullRefund(ctx context.Context, tx *sql.Tx, paymentID, userID uint64, orderNo string) (bool, error) {
	var grantID, couponID uint64
	err := tx.QueryRowContext(
		ctx,
		"SELECT id, coupon_id FROM coupon_grant WHERE used_payment_order_id = ? AND user_id = ? AND deleted_at IS NULL",
		paymentID, userID,
	).Scan(&grantID, &couponID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var lockedCoupon uint64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM coupon WHERE id = ? FOR UPDATE", couponID).Scan(&lockedCoupon); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrRestoreConflict
		}
		return false, err
	}
	var st string
	err = tx.QueryRowContext(
		ctx,
		`SELECT CAST(status AS CHAR) FROM coupon_grant
		 WHERE id = ? AND user_id = ? AND coupon_id = ? AND used_payment_order_id = ? AND deleted_at IS NULL FOR UPDATE`,
		grantID, userID, couponID, paymentID,
	).Scan(&st)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrRestoreConflict
		}
		return false, err
	}
	if st != "used" {
		return false, ErrRestoreConflict
	}
	delRes, err := tx.ExecContext(
		ctx,
		"DELETE FROM coupon_redemption WHERE biz_type = 'charge' AND biz_id = ? AND coupon_id = ? AND user_id = ? AND order_no = ?",
		paymentID, couponID, userID, orderNo,
	)
	if err != nil {
		return false, err
	}
	if aff, _ := delRes.RowsAffected(); aff != 1 {
		return false, ErrRestoreConflict
	}
	updRes, err := tx.ExecContext(
		ctx,
		`UPDATE coupon_grant SET status = 'unused', reserved_intent_id = NULL, used_payment_order_id = NULL, used_at = NULL
		 WHERE id = ? AND user_id = ? AND status = 'used' AND used_payment_order_id = ?`,
		grantID, userID, paymentID,
	)
	if err != nil {
		return false, err
	}
	if aff, _ := updRes.RowsAffected(); aff != 1 {
		return false, ErrRestoreConflict
	}
	return true, nil
}

func lockGrantInner(ctx context.Context, tx *sql.Tx, grantID, userID uint64, requireActiveTpl bool) (lockedGrant, error) {
	var couponID uint64
	err := tx.QueryRowContext(
		ctx,
		"SELECT coupon_id FROM coupon_grant WHERE id = ? AND user_id = ? AND deleted_at IS NULL",
		grantID, userID,
	).Scan(&couponID)
	if errors.Is(err, sql.ErrNoRows) {
		return lockedGrant{}, &HoldErr{Reason: "优惠券不存在或已失效"}
	}
	if err != nil {
		return lockedGrant{}, err
	}

	tplQuery := "SELECT id FROM coupon WHERE id = ? FOR UPDATE"
	if requireActiveTpl {
		tplQuery = "SELECT id FROM coupon WHERE id = ? AND deleted_at IS NULL AND status = 'active' FOR UPDATE"
	}
	var lockedCoupon uint64
	err = tx.QueryRowContext(ctx, tplQuery, couponID).Scan(&lockedCoupon)
	if errors.Is(err, sql.ErrNoRows) {
		return lockedGrant{}, &HoldErr{Reason: "优惠券不存在或已失效"}
	}
	if err != nil {
		return lockedGrant{}, err
	}

	nowParam := dbtime.FormatMySQLParam(time.Now().UTC())
	joinCond := "JOIN coupon c ON c.id = g.coupon_id"
	if requireActiveTpl {
		joinCond = "JOIN coupon c ON c.id = g.coupon_id AND c.deleted_at IS NULL AND c.status = 'active'"
	}
	var gr lockedGrant
	err = tx.QueryRowContext(
		ctx,
		`SELECT g.coupon_id, CAST(g.status AS CHAR) AS status, g.expired_at > ? AS unexpired,
		 g.reserved_intent_id, g.used_payment_order_id, CAST(c.discount_type AS CHAR) AS discount_type,
		 c.discount_value_cents, CAST(c.discount_percent * 100 AS SIGNED) AS percent_bp, c.min_charge_cents
		 FROM coupon_grant g `+joinCond+`
		 WHERE g.id = ? AND g.user_id = ? AND g.coupon_id = ? AND g.deleted_at IS NULL FOR UPDATE`,
		nowParam, grantID, userID, couponID,
	).Scan(
		&gr.couponID, &gr.status, &gr.unexpired, &gr.reservedIntent, &gr.usedByPayment,
		&gr.template.kind, &gr.template.fixed, &gr.template.percentBP, &gr.template.threshold,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return lockedGrant{}, &HoldErr{Reason: "优惠券不存在或已失效"}
	}
	if err != nil {
		return lockedGrant{}, err
	}
	return gr, nil
}
