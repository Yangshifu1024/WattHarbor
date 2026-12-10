package refund

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"

	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/mysql"
)

func TestManualRefundReviewIntegration(t *testing.T) {
	url := os.Getenv("TEST_MYSQL_URL")
	if url == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过人工退款真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sqlDB, err := mysql.Connect(ctx, url, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatalf("连接隔离测试库失败: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	conn, err := mysql.WrapLaravelDB(sqlDB, db.MySQL)
	if err != nil {
		t.Fatalf("包装测试连接失败: %v", err)
	}
	ctx = mysql.AttachContext(ctx, conn)

	const creator uint64 = 1<<53 + 17
	const reviewer = creator + 1
	rollback := errors.New("回滚退款测试夹具")
	for _, name := range []string{"单次审核", "兼容旧待审记录", "旧审核快照已变化", "额度不足", "审核驳回"} {
		t.Run(name, func(t *testing.T) {
			prefix := uuid.NewString()
			requestID := uuid.NewString()
			number := manualRefundNumber(requestID)
			err := db.Transaction(ctx, func(ctx context.Context) error {
				order, err := db.Table("charge_order").InsertGetID(ctx, db.Values{
					"order_no": prefix + "-C", "user_id": creator, "device_id": "refund-review-test", "port_no": 1,
					"business_status": "cancelled", "payment_status": "paid",
				})
				if err != nil {
					t.Fatalf("保存测试订单失败: %v", err)
				}
				payment, err := db.Table("payment_order").InsertGetID(ctx, db.Values{
					"order_no": prefix + "-P", "user_id": creator, "biz_type": "charge", "biz_id": order,
					"pay_method": "wechat", "status": "paid", "total_cents": 500, "paid_cents": 500,
				})
				if err != nil {
					t.Fatalf("保存支付单失败: %v", err)
				}
				if _, err := db.Table("charge_order").WhereEq("id", order).Update(ctx, db.Values{"payment_order_id": payment}); err != nil {
					t.Fatalf("绑定订单与支付单失败: %v", err)
				}
				req := ManualRequest{RequestID: requestID, AmountCents: 100, Reason: "退费"}
				created, err := CreateManualCtx(ctx, creator, uint64(order), req, scope.DataScope{Unrestricted: true})
				if err != nil || created.Number != number || created.NewRecordID == nil {
					t.Fatalf("发起退款失败: %+v %v", created, err)
				}
				id := *created.NewRecordID
				if name == "单次审核" {
					for _, actor := range []uint64{0, creator, reviewer} {
						rows, _, err := ListAdmin(ctx, sqlDB, paging.Page{Number: 1, Size: 10}, "", number, "", actor, scope.DataScope{Unrestricted: true})
						if err != nil || len(rows) != 1 || rows[0].CanReview != (actor == reviewer) || rows[0].CreatedAt == nil {
							t.Fatalf("审核列表应按发起人和角色投影权限与创建时间: actor=%d rows=%+v err=%v", actor, rows, err)
						}
					}
				}
				callbackApprove := ReviewRequest{ApproveComment: "已核对退款依据"}
				for _, approve := range []bool{true, false} {
					if _, err := ReviewManualCtx(ctx, number, creator, approve, callbackApprove, scope.DataScope{Unrestricted: true}); !errors.Is(err, ErrReviewCreator) {
						t.Fatalf("发起人审核应返回冲突，approve=%v err=%v", approve, err)
					}
				}

				switch name {
				case "兼容旧待审记录", "旧审核快照已变化":
					ident := refundIdentityEntity{number: number, payment: uint64(payment), userID: creator, bizType: "charge", bizID: uint64(order), cents: 100}
					if name == "旧审核快照已变化" {
						ident.userID--
					}
					snapshot, err := buildReviewSnapshot(ident)
					if err != nil {
						t.Fatal(err)
					}
					if err := db.Table("refund_review").Insert(ctx, db.Values{
						"refund_record_id": id, "first_signer": reviewer, "first_comment": "旧意见", "snapshot_json": string(snapshot),
					}); err != nil {
						t.Fatalf("保存旧待审记录失败: %v", err)
					}
				case "额度不足":
					if err := db.Table("refund_record").Insert(ctx, db.Values{
						"refund_no": prefix + "-R", "payment_order_id": payment, "user_id": creator,
						"biz_type": "charge", "biz_id": order, "refund_cents": 401, "status": "processing",
						"execution_policy": "automatic",
					}); err != nil {
						t.Fatalf("保存其他在途退款失败: %v", err)
					}
				}
				if name == "审核驳回" {
					review, err := ReviewManualCtx(ctx, number, reviewer, false, ReviewRequest{Reason: "审核依据不足"}, scope.DataScope{Unrestricted: true})
					if err != nil || review.Status != "rejected" {
						t.Fatalf("审核驳回失败: %q %v", review.Status, err)
					}
					row, err := loadRefundRowCtx(ctx, id, false)
					if err != nil || row.status != "rejected" || row.policy != "manual_review" {
						t.Fatalf("驳回单仍须禁止退款任务领取: %+v %v", row, err)
					}
					return rollback
				}

				review, err := ReviewManualCtx(ctx, number, reviewer, true, callbackApprove, scope.DataScope{Unrestricted: true})
				if name == "旧审核快照已变化" || name == "额度不足" {
					wantErr := ErrConflict
					if name == "额度不足" {
						wantErr = ErrReviewRefundLimit
					}
					if !errors.Is(err, wantErr) {
						t.Fatalf("审核应冲突: %v", err)
					}
					row, err := loadRefundRowCtx(ctx, id, false)
					if err != nil || row.status != "pending" || row.policy != "manual_review" {
						t.Fatalf("冲突后退款单应保持待审: %+v %v", row, err)
					}
					return rollback
				}
				if err != nil || review.ID != id || review.Status != "approved" {
					t.Fatalf("一次审核应通过: id=%d status=%q err=%v", review.ID, review.Status, err)
				}
				row, err := loadRefundRowCtx(ctx, id, false)
				if err != nil || row.status != "pending" || row.policy != "automatic" || !row.ready {
					t.Fatalf("审核通过后必须排期: %+v %v", row, err)
				}
				if name == "兼容旧待审记录" {
					if review.Previous == nil || review.Previous.Signer != strconv.FormatUint(reviewer, 10) || review.Previous.Comment != "旧意见" {
						t.Fatalf("本次审计应带出旧待审签署信息: %+v", review.Previous)
					}
					raw, err := db.Table("refund_review").WhereEq("refund_record_id", id).Value[string](ctx, "snapshot_json")
					if err != nil || raw != string(review.Previous.Snapshot) {
						t.Fatalf("旧待审快照应原样保留: %s %v", raw, err)
					}
				}
				var signer uint64
				var secondSigner sql.NullInt64
				var approvedAt sql.NullTime
				if err := db.From(ctx).QueryRowContext(ctx,
					"SELECT first_signer, second_signer, approved_at FROM refund_review WHERE refund_record_id = ?", id,
				).Scan(&signer, &secondSigner, &approvedAt); err != nil || signer != reviewer || secondSigner.Valid || !approvedAt.Valid {
					t.Fatalf("应持久化实际审核人及通过时间: reviewer=%d second=%v approved=%v err=%v", signer, secondSigner, approvedAt, err)
				}
				if _, err := ReviewManualCtx(ctx, number, reviewer+1, true, callbackApprove, scope.DataScope{Unrestricted: true}); !errors.Is(err, ErrConflict) {
					t.Fatalf("通过后再次审核应冲突: %v", err)
				}
				return rollback
			})
			if !errors.Is(err, rollback) {
				t.Fatalf("退款测试事务异常: %v", err)
			}
			count, err := db.Table("refund_record").WhereEq("refund_no", number).Count(ctx)
			if err != nil || count != 0 {
				t.Fatalf("测试退款记录未回滚: count=%d err=%v", count, err)
			}
		})
	}
}
