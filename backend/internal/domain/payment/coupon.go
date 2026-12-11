// Package payment 提供扫码充电预支付下单、钱包充值下单、优惠券报价/预占/核销/退回，
// 以及已验签支付回调的幂等到账与管理员支付单查询。
package payment

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"go.laravel.com/db"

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
	GrantID      uint64
	UserID       uint64
	Payment      uint64
	IntentID     string
	Total        int64
	Discount     int64
	InsuranceFee int64
	OrderNo      string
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

type couponTemplateEntity struct {
	Kind      string        `db:"discount_type"`
	Fixed     sql.NullInt64 `db:"discount_value_cents"`
	PercentBP sql.NullInt64 `db:"percent_bp"`
	Threshold int64         `db:"min_charge_cents"`
}

type lockedGrantEntity struct {
	CouponID       uint64         `db:"coupon_id"`
	Status         string         `db:"status"`
	Unexpired      bool           `db:"unexpired"`
	ReservedIntent sql.NullString `db:"reserved_intent_id"`
	UsedByPayment  sql.NullInt64  `db:"used_payment_order_id"`
	Template       couponTemplateEntity
}

type lockedGrantRowEntity struct {
	CouponID       uint64         `db:"coupon_id"`
	Status         string         `db:"status"`
	Unexpired      bool           `db:"unexpired"`
	ReservedIntent sql.NullString `db:"reserved_intent_id"`
	UsedByPayment  sql.NullInt64  `db:"used_payment_order_id"`
	Kind           string         `db:"discount_type"`
	Fixed          sql.NullInt64  `db:"discount_value_cents"`
	PercentBP      sql.NullInt64  `db:"percent_bp"`
	Threshold      int64          `db:"min_charge_cents"`
}

type checkoutCouponRowEntity struct {
	GrantID   uint64        `db:"grant_id"`
	Name      string        `db:"name"`
	Status    string        `db:"status"`
	Unexpired bool          `db:"unexpired"`
	Kind      string        `db:"discount_type"`
	Fixed     sql.NullInt64 `db:"discount_value_cents"`
	PercentBP sql.NullInt64 `db:"percent_bp"`
	Threshold int64         `db:"min_charge_cents"`
}

type intentExpiryEntity struct {
	IntentID      string        `db:"intent_id"`
	CouponGrantID sql.NullInt64 `db:"coupon_grant_id"`
	Status        string        `db:"status"`
	Expired       int64         `db:"expired"`
}

type redemptionRowEntity struct {
	CouponID      uint64 `db:"coupon_id"`
	UserID        uint64 `db:"user_id"`
	DiscountCents int64  `db:"discount_cents"`
	OrderNo       string `db:"order_no"`
}

type releaseReservationGrantEntity struct {
	Status         string         `db:"status"`
	ReservedIntent sql.NullString `db:"reserved_intent_id"`
	UsedByPayment  sql.NullInt64  `db:"used_payment_order_id"`
}

type restoreGrantEntity struct {
	ID       uint64 `db:"id"`
	CouponID uint64 `db:"coupon_id"`
}

// PayableCents 按标价减去折扣得到实付现金（至少保留 1 分钱）。
func PayableCents(total, discount int64) (int64, bool) {
	if discount < 0 || total <= discount {
		return 0, false
	}
	return total - discount, true
}

// PayableWithInsuranceCents 计算含充电保费的实付现金（分）。
// 未投保时至少保留 1 分充电实付；投保时优惠券可全额抵扣充电费用（仅保留保费部分），但不得抵扣保费且总实付不少于 1 分。
func PayableWithInsuranceCents(total, discount, insuranceFee int64) (int64, bool) {
	if total < 1 || discount < 0 || insuranceFee < 0 {
		return 0, false
	}
	if insuranceFee == 0 {
		return PayableCents(total, discount)
	}
	if discount > total {
		return 0, false
	}
	payable := (total - discount) + insuranceFee
	if payable < 1 {
		return 0, false
	}
	return payable, true
}

// DiscountCents 按券型与最低门槛计算可抵扣金额（分），百分比券按四舍五入保留至少 1 分实付。
func DiscountCents(total int64, kind string, fixed, percentBP *int64, threshold int64) (int64, string) {
	return DiscountCentsWithInsurance(total, 0, kind, fixed, percentBP, threshold)
}

// DiscountCentsWithInsurance 按券型计算充电部分的抵扣金额（分）；投保时允许充电实付降至 0，门槛仍仅按充电标价计算。
func DiscountCentsWithInsurance(total, insuranceFee int64, kind string, fixed, percentBP *int64, threshold int64) (int64, string) {
	if total < 1 || insuranceFee < 0 || threshold < 0 {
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
		capDiscount := total - 1
		if insuranceFee > 0 {
			capDiscount = total
		}
		discount = min(*fixed, capDiscount)
	case "percentage":
		if percentBP == nil || *percentBP < 1 || *percentBP >= 10_000 {
			return 0, "优惠券参数无效"
		}
		minKeep := int64(1)
		if insuranceFee > 0 {
			minKeep = 0
		}
		keep := (total*(*percentBP) + 5_000) / 10_000
		if keep < minKeep {
			keep = minKeep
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

// templateDiscountWithInsurance 按券型计算充电部分的抵扣金额（分）。

func templateDiscountWithInsurance(total, insuranceFee int64, tpl couponTemplateEntity) (int64, string) {
	var fixedPtr, bpPtr *int64
	if tpl.Fixed.Valid {
		v := tpl.Fixed.Int64
		fixedPtr = &v
	}
	if tpl.PercentBP.Valid {
		v := tpl.PercentBP.Int64
		bpPtr = &v
	}
	return DiscountCentsWithInsurance(total, insuranceFee, tpl.Kind, fixedPtr, bpPtr, tpl.Threshold)
}

func judgeCoupon(total, insuranceFee int64, status string, unexpired bool, tpl couponTemplateEntity) (bool, int64, string) {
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
	discount, reason := templateDiscountWithInsurance(total, insuranceFee, tpl)
	if reason != "" {
		return false, 0, reason
	}
	return true, discount, ""
}

func buildQuotedCoupon(totalCents, insuranceFee int64, gid uint64, name, status string, unexpired bool, tpl couponTemplateEntity) QuotedCoupon {
	usable, discount, reason := judgeCoupon(totalCents, insuranceFee, status, unexpired, tpl)
	payable := max(totalCents, 0) + max(insuranceFee, 0)
	if usable {
		if p, ok := PayableWithInsuranceCents(totalCents, discount, insuranceFee); ok {
			payable = p
		}
	}
	return QuotedCoupon{
		GrantID:       gid,
		Name:          name,
		DiscountType:  tpl.Kind,
		DiscountCents: discount,
		PayableCents:  payable,
		Usable:        usable,
		Reason:        reason,
	}
}

const expiryBatchSize = 32

// releaseCheckoutExpiredCtx 优先清理本次报价或支付所需的端口和券，再处理用户名下的一小批历史意图。
func releaseCheckoutExpiredCtx(ctx context.Context, userID uint64, portCode string, grantID uint64) error {
	expired := func() *db.Query {
		return db.Table("charge_payment_intent").WhereEq("status", "initiated").WhereRaw("expires_at <= UTC_TIMESTAMP(3)")
	}
	ids, err := expired().WhereEq("user_id", userID).OrderBy("expires_at").OrderBy("intent_id").
		Limit(expiryBatchSize).Pluck[string](ctx, "intent_id")
	if err != nil {
		return err
	}
	// 两个生成列分别有唯一索引，命中的目标不受历史积压或分页排序影响。
	if portCode != "" {
		target, err := expired().WhereEq("active_port_code", portCode).Pluck[string](ctx, "intent_id")
		if err != nil {
			return err
		}
		ids = append(ids, target...)
	}
	if grantID != 0 {
		target, err := expired().WhereEq("active_coupon_grant_id", grantID).WhereEq("user_id", userID).Pluck[string](ctx, "intent_id")
		if err != nil {
			return err
		}
		ids = append(ids, target...)
	}
	return releaseExpiredIDsCtx(ctx, ids)
}

// releaseExpiredIDsCtx 在事务内按意图、模板、发放记录的顺序锁定并复核。查询参数量受批大小限制。
func releaseExpiredIDsCtx(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	lRows, err := db.Select[intentExpiryEntity](
		ctx,
		`SELECT intent_id, coupon_grant_id, CAST(status AS CHAR) AS status,
		 CAST((expires_at <= UTC_TIMESTAMP(3)) AS SIGNED) AS expired
		 FROM charge_payment_intent WHERE intent_id IN (?) ORDER BY intent_id FOR UPDATE`,
		db.In(ids),
	)
	if err != nil {
		return err
	}

	var expiredIDs []string
	grantSet := make(map[uint64]struct{})
	var grantIDs []uint64
	for _, lr := range lRows {
		if lr.Status == "initiated" && lr.Expired == 1 {
			expiredIDs = append(expiredIDs, lr.IntentID)
			if lr.CouponGrantID.Valid && lr.CouponGrantID.Int64 > 0 {
				g := uint64(lr.CouponGrantID.Int64)
				if _, seen := grantSet[g]; !seen {
					grantSet[g] = struct{}{}
					grantIDs = append(grantIDs, g)
				}
			}
		}
	}
	if len(expiredIDs) == 0 {
		return nil
	}

	slices.Sort(grantIDs)
	if len(grantIDs) > 0 {
		tplIDs, err := db.Table("coupon_grant").
			Distinct().
			WhereIn("id", grantIDs).
			OrderBy("coupon_id").
			Pluck[uint64](ctx, "coupon_id")
		if err != nil {
			return err
		}
		slices.Sort(tplIDs)
		if len(tplIDs) > 0 {
			if _, err := db.Table("coupon").
				WhereIn("id", tplIDs).
				OrderBy("id").
				LockForUpdate().
				Pluck[uint64](ctx, "id"); err != nil {
				return err
			}
		}
		if _, err := db.Table("coupon_grant").WhereIn("id", grantIDs).OrderBy("id").LockForUpdate().Pluck[uint64](ctx, "id"); err != nil {
			return err
		}
		// 同时匹配意图与发放记录，迟到回调或重占后的新绑定不能被旧意图释放。
		if _, err := db.Exec(ctx, `UPDATE coupon_grant g JOIN charge_payment_intent i
			ON i.coupon_grant_id=g.id AND i.user_id=g.user_id AND i.intent_id=g.reserved_intent_id
			SET g.status='unused',g.reserved_intent_id=NULL
			WHERE i.intent_id IN (?) AND g.status='reserved'`, db.In(expiredIDs)); err != nil {
			return err
		}
	}
	_, err = db.Table("charge_payment_intent").WhereIn("intent_id", expiredIDs).WhereEq("status", "initiated").
		WhereRaw("expires_at <= UTC_TIMESTAMP(3)").Update(ctx, db.Values{"status": "expired"})
	return err
}

func checkoutCouponQuery(nowParam any, userID uint64) *db.Query {
	return db.Table("coupon_grant as g").
		JoinOn("coupon as c", func(q *db.Query) *db.Query {
			return q.WhereColumn("c.id", "=", "g.coupon_id").WhereNull("c.deleted_at").WhereEq("c.status", "active")
		}).
		Select("g.id as grant_id", "c.name", "c.discount_value_cents", "c.min_charge_cents").
		SelectRaw("CAST(g.status AS CHAR) AS status").
		SelectRaw("g.expired_at > ? AS unexpired", nowParam).
		SelectRaw("CAST(c.discount_type AS CHAR) AS discount_type").
		SelectRaw("CAST(c.discount_percent * 100 AS SIGNED) AS percent_bp").
		WhereEq("g.user_id", userID).
		WhereNull("g.deleted_at").
		WhereIn("g.status", []string{"unused", "reserved"}).
		WhereRaw("g.expired_at > ?", nowParam)
}

// ListForCheckoutCtx 在 ctx 事务内读取用户的前 100 张候选券及明确指定的券，并试算折扣。
func ListForCheckoutCtx(ctx context.Context, userID uint64, totalCents int64, selectedID uint64) ([]QuotedCoupon, error) {
	return ListForCheckoutWithInsuranceCtx(ctx, userID, totalCents, 0, selectedID)
}

// ListForCheckoutWithInsuranceCtx 在 ctx 事务内读取候选券并按投保状态试算折扣。
func ListForCheckoutWithInsuranceCtx(ctx context.Context, userID uint64, totalCents, insuranceFee int64, selectedID uint64) ([]QuotedCoupon, error) {
	nowParam := dbtime.FormatMySQLParam(time.Now().UTC())
	query := checkoutCouponQuery(nowParam, userID)
	rows, err := query.OrderBy("g.expired_at").OrderBy("g.id").Limit(100).Get[checkoutCouponRowEntity](ctx)
	if err != nil {
		return nil, err
	}
	// 默认列表有界。已选券未进入首页时使用主键并再次限定归属与效期。
	if selectedID != 0 && !slices.ContainsFunc(rows, func(r checkoutCouponRowEntity) bool { return r.GrantID == selectedID }) {
		selected, err := checkoutCouponQuery(nowParam, userID).WhereEq("g.id", selectedID).Get[checkoutCouponRowEntity](ctx)
		if err != nil {
			return nil, err
		}
		rows = append(rows, selected...)
	}
	items := make([]QuotedCoupon, 0, len(rows))
	for _, r := range rows {
		items = append(items, buildQuotedCoupon(totalCents, insuranceFee, r.GrantID, r.Name, r.Status, r.Unexpired, couponTemplateEntity{
			Kind:      r.Kind,
			Fixed:     r.Fixed,
			PercentBP: r.PercentBP,
			Threshold: r.Threshold,
		}))
	}
	return items, nil
}

func evalHoldGrant(gr lockedGrantEntity, totalCents, insuranceFee int64) (int64, error) {
	if gr.Status != "unused" || !gr.Unexpired {
		return 0, &HoldErr{Reason: holdBlockReason(gr.Status, gr.Unexpired)}
	}
	discount, reason := templateDiscountWithInsurance(totalCents, insuranceFee, gr.Template)
	if reason != "" {
		return 0, &HoldErr{Reason: reason}
	}
	return discount, nil
}

// PrepareHoldCtx 在 ctx 写事务中先锁模板再锁发放记录，校验并计算本单折扣（分）。
func PrepareHoldCtx(ctx context.Context, userID, grantID uint64, totalCents int64) (int64, error) {
	return PrepareHoldWithInsuranceCtx(ctx, userID, grantID, totalCents, 0)
}

// PrepareHoldWithInsuranceCtx 在 ctx 写事务中按投保状态校验并计算优惠券折扣（分）。
func PrepareHoldWithInsuranceCtx(ctx context.Context, userID, grantID uint64, totalCents, insuranceFee int64) (int64, error) {
	gr, err := lockGrantInnerCtx(ctx, grantID, userID, true)
	if err != nil {
		return 0, err
	}
	return evalHoldGrant(gr, totalCents, insuranceFee)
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

// MarkReservedCtx 在 ctx 事务中将已锁定的未使用发放记录标记为预占状态，绑定到对应支付意图。
func MarkReservedCtx(ctx context.Context, userID, grantID uint64, intentID string) error {
	aff, err := db.Table("coupon_grant").
		WhereEq("id", grantID).
		WhereEq("user_id", userID).
		WhereEq("status", "unused").
		WhereNull("deleted_at").
		Update(ctx, db.Values{
			"status":             "reserved",
			"reserved_intent_id": intentID,
		})
	if err != nil {
		return err
	}
	if aff != 1 {
		return &HoldErr{Reason: "该券已预占在未完成的支付中"}
	}
	return nil
}

func validateRedemptionForGrant(gr lockedGrantEntity, r Redemption) error {
	if gr.Status != "reserved" || !gr.ReservedIntent.Valid || gr.ReservedIntent.String != r.IntentID {
		return ErrCouponHold
	}
	discount, reason := templateDiscountWithInsurance(r.Total, r.InsuranceFee, gr.Template)
	if reason != "" || discount != r.Discount {
		return ErrCouponHold
	}
	if _, ok := PayableWithInsuranceCents(r.Total, discount, r.InsuranceFee); !ok {
		return ErrCouponHold
	}
	return nil
}

// RedeemCtx 在 ctx 事务中核销预占优惠券并支持同一支付单幂等重放检验。
func RedeemCtx(ctx context.Context, r Redemption) error {
	gr, err := lockGrantInnerCtx(ctx, r.GrantID, r.UserID, false)
	if err != nil {
		return ErrCouponHold
	}
	if gr.Status == "used" && gr.UsedByPayment.Valid && uint64(gr.UsedByPayment.Int64) == r.Payment {
		return verifyExistingRedemptionCtx(ctx, gr.CouponID, r)
	}
	if err := validateRedemptionForGrant(gr, r); err != nil {
		return err
	}
	nowParam := dbtime.FormatMySQLParam(time.Now().UTC())
	aff, err := db.Table("coupon_grant").
		WhereEq("id", r.GrantID).
		WhereEq("user_id", r.UserID).
		WhereEq("status", "reserved").
		WhereEq("reserved_intent_id", r.IntentID).
		Update(ctx, db.Values{
			"status":                "used",
			"reserved_intent_id":    nil,
			"used_payment_order_id": r.Payment,
			"used_at":               nowParam,
		})
	if err != nil {
		return err
	}
	if aff != 1 {
		return ErrCouponHold
	}
	if err := db.Table("coupon_redemption").Insert(ctx, db.Values{
		"coupon_id":      gr.CouponID,
		"user_id":        r.UserID,
		"biz_type":       "charge",
		"biz_id":         r.Payment,
		"discount_cents": r.Discount,
		"order_no":       r.OrderNo,
	}); err != nil {
		if mysql.IsUniqueViolation(err) {
			return verifyExistingRedemptionCtx(ctx, gr.CouponID, r)
		}
		return err
	}
	return nil
}

func verifyExistingRedemptionCtx(ctx context.Context, couponID uint64, r Redemption) error {
	row, err := db.Table("coupon_redemption").
		Select("coupon_id", "user_id", "discount_cents", "order_no").
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", r.Payment).
		LockForUpdate().
		First[redemptionRowEntity](ctx)
	if db.IsNotFound(err) {
		return ErrCouponHold
	}
	if err != nil {
		return err
	}
	if row.CouponID == couponID && row.UserID == r.UserID && row.DiscountCents == r.Discount && row.OrderNo == r.OrderNo {
		return nil
	}
	return ErrCouponHold
}

// ReleaseReservationCtx 在迟到付款未创建充电单的 ctx 事务中安全释放预占券回 unused。
func ReleaseReservationCtx(ctx context.Context, grantID, userID uint64, intentID string, paymentID uint64) error {
	couponID, err := db.Table("coupon_grant").
		WhereEq("id", grantID).
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		Value[uint64](ctx, "coupon_id")
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := db.Table("coupon").WhereEq("id", couponID).LockForUpdate().Value[uint64](ctx, "id"); db.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}

	row, err := db.Table("coupon_grant").
		SelectRaw("CAST(status AS CHAR) AS status").
		Select("reserved_intent_id", "used_payment_order_id").
		WhereEq("id", grantID).
		WhereEq("user_id", userID).
		WhereEq("coupon_id", couponID).
		WhereNull("deleted_at").
		LockForUpdate().
		First[releaseReservationGrantEntity](ctx)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if row.UsedByPayment.Valid && uint64(row.UsedByPayment.Int64) == paymentID {
		return ErrConflict
	}
	if row.Status != "reserved" || !row.ReservedIntent.Valid || row.ReservedIntent.String != intentID {
		return nil
	}
	aff, err := db.Table("coupon_grant").
		WhereEq("id", grantID).
		WhereEq("user_id", userID).
		WhereEq("status", "reserved").
		WhereEq("reserved_intent_id", intentID).
		Update(ctx, db.Values{
			"status":             "unused",
			"reserved_intent_id": nil,
		})
	if err != nil {
		return err
	}
	if aff != 1 {
		return ErrConflict
	}
	return nil
}

// RestoreFullRefundCtx 在 ctx 事务中将全额退款订单关联的已核销优惠券退回可用并清理核销记录。
func RestoreFullRefundCtx(ctx context.Context, paymentID, userID uint64, orderNo string) (bool, error) {
	gr, err := db.Table("coupon_grant").
		Select("id", "coupon_id").
		WhereEq("used_payment_order_id", paymentID).
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		First[restoreGrantEntity](ctx)
	if db.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := db.Table("coupon").WhereEq("id", gr.CouponID).LockForUpdate().Value[uint64](ctx, "id"); err != nil {
		if db.IsNotFound(err) {
			return false, ErrRestoreConflict
		}
		return false, err
	}
	st, err := db.Table("coupon_grant").
		SelectRaw("CAST(status AS CHAR) AS status").
		WhereEq("id", gr.ID).
		WhereEq("user_id", userID).
		WhereEq("coupon_id", gr.CouponID).
		WhereEq("used_payment_order_id", paymentID).
		WhereNull("deleted_at").
		LockForUpdate().
		Value[string](ctx, "status")
	if err != nil {
		if db.IsNotFound(err) {
			return false, ErrRestoreConflict
		}
		return false, err
	}
	if st != "used" {
		return false, ErrRestoreConflict
	}
	delAff, err := db.Table("coupon_redemption").
		WhereEq("biz_type", "charge").
		WhereEq("biz_id", paymentID).
		WhereEq("coupon_id", gr.CouponID).
		WhereEq("user_id", userID).
		WhereEq("order_no", orderNo).
		Delete(ctx)
	if err != nil {
		return false, err
	}
	if delAff != 1 {
		return false, ErrRestoreConflict
	}
	updAff, err := db.Table("coupon_grant").
		WhereEq("id", gr.ID).
		WhereEq("user_id", userID).
		WhereEq("status", "used").
		WhereEq("used_payment_order_id", paymentID).
		Update(ctx, db.Values{
			"status":                "unused",
			"reserved_intent_id":    nil,
			"used_payment_order_id": nil,
			"used_at":               nil,
		})
	if err != nil {
		return false, err
	}
	if updAff != 1 {
		return false, ErrRestoreConflict
	}
	return true, nil
}

func lockGrantInnerCtx(ctx context.Context, grantID, userID uint64, requireActiveTpl bool) (lockedGrantEntity, error) {
	couponID, err := db.Table("coupon_grant").
		WhereEq("id", grantID).
		WhereEq("user_id", userID).
		WhereNull("deleted_at").
		Value[uint64](ctx, "coupon_id")
	if db.IsNotFound(err) {
		return lockedGrantEntity{}, &HoldErr{Reason: "优惠券不存在或已失效"}
	}
	if err != nil {
		return lockedGrantEntity{}, err
	}

	tplQ := db.Table("coupon").WhereEq("id", couponID)
	if requireActiveTpl {
		tplQ = tplQ.WhereNull("deleted_at").WhereEq("status", "active")
	}
	if _, err := tplQ.LockForUpdate().Value[uint64](ctx, "id"); db.IsNotFound(err) {
		return lockedGrantEntity{}, &HoldErr{Reason: "优惠券不存在或已失效"}
	} else if err != nil {
		return lockedGrantEntity{}, err
	}

	nowParam := dbtime.FormatMySQLParam(time.Now().UTC())
	grantQ := db.Table("coupon_grant as g").
		Select("g.coupon_id", "g.reserved_intent_id", "g.used_payment_order_id", "c.discount_value_cents", "c.min_charge_cents").
		SelectRaw("CAST(g.status AS CHAR) AS status").
		SelectRaw("g.expired_at > ? AS unexpired", nowParam).
		SelectRaw("CAST(c.discount_type AS CHAR) AS discount_type").
		SelectRaw("CAST(c.discount_percent * 100 AS SIGNED) AS percent_bp").
		WhereEq("g.id", grantID).
		WhereEq("g.user_id", userID).
		WhereEq("g.coupon_id", couponID).
		WhereNull("g.deleted_at").
		LockForUpdate()
	if requireActiveTpl {
		grantQ = grantQ.JoinOn("coupon as c", func(q *db.Query) *db.Query {
			return q.WhereColumn("c.id", "=", "g.coupon_id").WhereNull("c.deleted_at").WhereEq("c.status", "active")
		})
	} else {
		grantQ = grantQ.Join("coupon as c", "c.id", "=", "g.coupon_id")
	}
	row, err := grantQ.First[lockedGrantRowEntity](ctx)
	if db.IsNotFound(err) {
		return lockedGrantEntity{}, &HoldErr{Reason: "优惠券不存在或已失效"}
	}
	if err != nil {
		return lockedGrantEntity{}, err
	}
	return lockedGrantEntity{
		CouponID:       row.CouponID,
		Status:         row.Status,
		Unexpired:      row.Unexpired,
		ReservedIntent: row.ReservedIntent,
		UsedByPayment:  row.UsedByPayment,
		Template: couponTemplateEntity{
			Kind:      row.Kind,
			Fixed:     row.Fixed,
			PercentBP: row.PercentBP,
			Threshold: row.Threshold,
		},
	}, nil
}
