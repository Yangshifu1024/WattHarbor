package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.laravel.com/db"
	"go.laravel.com/web"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/domain/refund"
	"wattharbor/internal/platform/mysql"
)

func TestBillingManualRefundReviewerAccessIntegration(t *testing.T) {
	url := os.Getenv("TEST_MYSQL_URL")
	if url == "" {
		t.Skip("缺少 TEST_MYSQL_URL，跳过退款审核接口真库测试")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sqlDB, err := mysql.Connect(ctx, url, mysql.DefaultPoolLimits(), mysql.IsolationReadCommitted)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	conn, err := mysql.WrapLaravelDB(sqlDB, db.MySQL)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{db: sqlDB}

	requestID := uuid.NewString()
	rollback := errors.New("回滚退款接口夹具")
	err = db.Transaction(mysql.AttachContext(ctx, conn), func(ctx context.Context) error {
		insert := func(table string, values db.Values) uint64 {
			t.Helper()
			id, err := db.Table(table).InsertGetID(ctx, values)
			if err != nil {
				t.Fatalf("写测试夹具 %s: %v", table, err)
			}
			return uint64(id)
		}
		admin := func(suffix string, role rbac.Role) *identity.AdminProfile {
			t.Helper()
			roleID, err := db.Table("role").WhereEq("active_code", string(role)).Value[uint64](ctx, "id")
			if err != nil {
				t.Fatal(err)
			}
			name := requestID + suffix
			id := insert("admin_user", db.Values{"username": name, "password_hash": "测试占位符", "role_id": roleID})
			return &identity.AdminProfile{ID: id, RoleID: roleID, Role: string(role), Username: name, Permissions: rbac.PermissionCodes(role)}
		}
		creator := admin("-creator", rbac.CustomerFinance)
		reviewer := admin("-reviewer", rbac.CustomerFinance)
		other := admin("-other", rbac.CustomerAdmin)

		orderID := insert("charge_order", db.Values{
			"order_no": requestID + "-C", "user_id": 1, "device_id": "refund-handler-test", "port_no": 1,
			"business_status": "cancelled", "payment_status": "paid",
		})
		paymentID := insert("payment_order", db.Values{
			"order_no": requestID + "-P", "user_id": 1, "biz_type": "charge", "biz_id": orderID, "pay_method": "wechat",
			"status": "paid", "total_cents": 500, "paid_cents": 500,
		})
		if _, err := db.Table("charge_order").WhereEq("id", orderID).Update(ctx, db.Values{"payment_order_id": paymentID}); err != nil {
			t.Fatal(err)
		}
		ref, err := refund.CreateManualCtx(ctx, creator.ID, orderID, refund.ManualRequest{RequestID: requestID, AmountCents: 100, Reason: "测试退款"}, scope.DataScope{Unrestricted: true})
		if err != nil {
			t.Fatal(err)
		}
		request := func(profile *identity.AdminProfile, method, path, body string) *web.Request {
			reqCtx := context.WithValue(ctx, adminAuthContextKey{}, adminAuthEntity{profile: profile})
			req := httptest.NewRequestWithContext(reqCtx, method, path, strings.NewReader(body))
			req.SetPathValue("number", ref.Number)
			return web.NewRequest(req)
		}
		list := func(profile *identity.AdminProfile, wantReview bool) {
			t.Helper()
			resp := svc.handleBillingRefundsList(request(profile, http.MethodGet, "/refunds?refund_no="+ref.Number, ""))
			var body struct {
				Data struct {
					Items []billingRefundReply `json:"items"`
				} `json:"data"`
			}
			if err := json.Unmarshal(resp.Body, &body); err != nil || resp.Status != http.StatusOK || len(body.Data.Items) != 1 {
				t.Fatalf("读取退款列表失败，status=%d body=%s err=%v", resp.Status, resp.Body, err)
			}
			item := body.Data.Items[0]
			if item.CanApprove != wantReview || item.CanReject != wantReview || item.CanRetry {
				t.Fatalf("退款列表操作权限错误，角色=%s 审核=%t 驳回=%t 重试=%t", profile.Role, item.CanApprove, item.CanReject, item.CanRetry)
			}
		}
		list(creator, false)
		list(reviewer, true)
		list(other, false)
		approve := func(profile *identity.AdminProfile) *web.Response {
			return svc.handleBillingRefundApprove(request(profile, http.MethodPost, "/refunds/"+ref.Number+"/approve", `{"approve_comment":"测试同意"}`))
		}
		if got := approve(other).Status; got != http.StatusForbidden {
			t.Fatalf("非财务角色审核应返回 403，实际 %d", got)
		}
		if got := approve(creator).Status; got != http.StatusConflict {
			t.Fatalf("发起人自审应返回 409，实际 %d", got)
		}
		count, err := db.Table("audit_log").WhereEq("module", "refund").WhereEq("action", "review_creator_conflict").
			WhereEq("actor_id", creator.ID).WhereEq("target_id", strconv.FormatUint(*ref.NewRecordID, 10)).Count(ctx)
		if err != nil || count != 1 {
			t.Fatalf("自审拒绝必须提交审计: count=%d err=%v", count, err)
		}
		if got := approve(reviewer); got.Status != http.StatusOK || !strings.Contains(string(got.Body), `"review_status":"approved"`) {
			t.Fatalf("独立财务首次审核应通过，status=%d body=%s", got.Status, got.Body)
		}
		list(reviewer, false)
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("退款接口测试事务异常: %v", err)
	}
	count, err := db.Table("manual_refund_request").WhereEq("request_id", requestID).Count(mysql.AttachContext(ctx, conn))
	if err != nil || count != 0 {
		t.Fatalf("退款接口夹具未回滚: count=%d err=%v", count, err)
	}
}
