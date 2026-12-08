package central

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/core/cards"
	"wattharbor/internal/core/cardswipe"
	"wattharbor/internal/core/charging"
	"wattharbor/internal/core/paging"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/httpapi"
)

var workerStreams = [5]string{
	"charge_events_stream",
	"charge_ended_stream",
	"refund_required_stream",
	"refund_succeeded_stream",
	"device_event_stream",
}

func (s *Service) handleCardsBalance(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	cardNo, _ := paging.QueryFirst(r.Request.URL.RawQuery, "card_no")
	if !cards.ValidCardNumber(cardNo) {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "卡号须为非零32位十进制整数", nil)
	}
	if s.db == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "卡状态及余额暂不可读取", nil)
	}
	bal, err := cardswipe.GetBalance(r.Context(), s.db, cardNo)
	if err != nil {
		slog.Warn("读取设备在线卡余额失败", "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "卡状态及余额暂不可读取", nil)
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", bal)
}

func (s *Service) handleCardsSwipe(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	raw, err := io.ReadAll(io.LimitReader(r.Request.Body, (16<<10)+1))
	if err != nil || len(raw) > (16<<10) {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "刷卡事件、卡号、端口无效", nil)
	}
	var in cardswipe.Swipe
	if err := json.Unmarshal(raw, &in); err != nil || !in.Valid() {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "刷卡事件、卡号、端口无效", nil)
	}
	if s.db == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "刷卡请求暂不可读取或保存", nil)
	}
	op, err := cardswipe.ApplySwipe(r.Context(), s.db, s.gateway, in)
	if err != nil {
		var confErr cardswipe.ConflictError
		var decErr cardswipe.DeclinedError
		switch {
		case errors.As(err, &confErr):
			return httpapi.WebRespond(reqID, http.StatusConflict, 2009, confErr.Message, nil)
		case errors.As(err, &decErr):
			return httpapi.WebRespond(reqID, http.StatusConflict, 2009, decErr.Message, map[string]bool{
				"insufficient_balance": decErr.InsufficientBalance,
			})
		default:
			slog.Warn("刷卡请求未完成", "error", err)
			return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "刷卡请求暂不可读取或保存", nil)
		}
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", op)
}

func (s *Service) handlePaidStarts(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	afterStr, ok := paging.QueryFirst(r.Request.URL.RawQuery, "after_id")
	if !ok {
		afterStr = "0"
	}
	afterID, valid := parseUnsignedDecimal(afterStr)
	if !valid {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "invalid paid start cursor", nil)
	}
	if s.db == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "paid orders unavailable", nil)
	}
	items, err := charging.PendingPaidStarts(r.Context(), s.db, afterID)
	if err != nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "paid orders unavailable", nil)
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", map[string]any{"items": items})
}

func (s *Service) handleStartAuthorization(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	orderNo := strings.TrimSpace(r.PathValue("order_no"))
	if orderNo == "" || len(orderNo) > 64 {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "invalid order number", nil)
	}
	if s.db == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "order storage unavailable", nil)
	}
	auth, err := charging.AuthorizeStart(r.Context(), s.db, orderNo)
	if err != nil {
		switch {
		case errors.Is(err, charging.ErrOrderNotPaid):
			return httpapi.WebRespond(reqID, http.StatusConflict, 2000, "order is not fully paid", nil)
		case errors.Is(err, charging.ErrCardSnapshotInvalid):
			return httpapi.WebRespond(reqID, http.StatusConflict, 2000, "冻结卡号无效", nil)
		default:
			return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "order storage unavailable", nil)
		}
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", auth)
}

func (s *Service) handleStopAuthorization(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	orderNo := r.PathValue("order_no")
	uidStr, ok := paging.QueryFirst(r.Request.URL.RawQuery, "user_id")
	var userID uint64
	var valid bool
	if ok {
		userID, valid = parseUnsignedDecimal(uidStr)
	}
	if !valid || userID == 0 || orderNo == "" {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "invalid stop authorization request", nil)
	}
	if s.db == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "order storage unavailable", nil)
	}
	reply, err := charging.FreezeForUser(r.Context(), s.db, orderNo, userID)
	if err != nil {
		switch {
		case errors.Is(err, charging.ErrNotCharging):
			return httpapi.WebRespond(reqID, http.StatusConflict, 2000, "order is not charging for this user", nil)
		case errors.Is(err, charging.ErrPortIdentity):
			return httpapi.WebRespond(reqID, http.StatusConflict, 2000, "port identity unavailable", nil)
		case errors.Is(err, charging.ErrStopCutoff):
			return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "计费截止暂时无法保存", nil)
		default:
			return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "order storage unavailable", nil)
		}
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", reply)
}

func (s *Service) handleStartResult(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	orderNo := r.PathValue("order_no")
	raw, err := io.ReadAll(io.LimitReader(r.Request.Body, (16<<10)+1))
	if err != nil || len(raw) > (16<<10) {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "invalid start result", nil)
	}
	var in charging.StartResult
	if err := json.Unmarshal(raw, &in); err != nil || !in.ValidRequest(orderNo) {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "invalid start result", nil)
	}
	if s.db == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "start result persistence failed", nil)
	}
	replayed, err := charging.ApplyStartResult(r.Context(), s.db, &in)
	if err != nil {
		if errors.Is(err, charging.ErrConflict) {
			return httpapi.WebRespond(reqID, http.StatusConflict, 2000, "start result conflicts with order", nil)
		}
		slog.Warn("保存启动回执失败", "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "start result persistence failed", nil)
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", map[string]bool{
		"accepted": true,
		"replayed": replayed,
	})
}

func (s *Service) handleEndResult(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	orderNo := r.PathValue("order_no")
	raw, err := io.ReadAll(io.LimitReader(r.Request.Body, (64<<10)+1))
	if err != nil || len(raw) > (64<<10) {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "invalid end result", nil)
	}
	var in charging.EndResult
	if err := json.Unmarshal(raw, &in); err != nil || in.OrderNo != orderNo {
		return httpapi.WebRespond(reqID, http.StatusBadRequest, 1005, "invalid end result", nil)
	}
	if s.db == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "end result persistence failed", nil)
	}
	replayed, err := charging.ApplyEndResult(r.Context(), s.db, &in)
	if err != nil {
		if errors.Is(err, charging.ErrConflict) {
			return httpapi.WebRespond(reqID, http.StatusConflict, 2000, "end result conflicts with order", nil)
		}
		slog.Warn("保存结束回执失败", "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5001, "end result persistence failed", nil)
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", map[string]bool{
		"accepted": true,
		"replayed": replayed,
	})
}

func (s *Service) handleBillingDispatch(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	if s.db == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "计费任务稍后重试", map[string]int{"completed": 0})
	}
	completed, err := charging.RunBillingBatch(r.Context(), s.db)
	data := map[string]int{"completed": completed}
	if err != nil {
		slog.Warn("计费任务扫描未完成", "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "计费任务稍后重试", data)
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", data)
}

func (s *Service) handleAutoStopDispatch(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	if s.autoStop == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "auto stop sweep incomplete; retry scheduled", map[string]int{"stopped": 0})
	}
	var cursor uint64
	stopped, err := s.autoStop.Sweep(r.Context(), &cursor)
	data := map[string]int{"stopped": stopped}
	if err != nil {
		slog.Warn("内网自动停机扫描等待重试", "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "auto stop sweep incomplete; retry scheduled", data)
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", data)
}

func (s *Service) handleDeviceAlertsSync(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	if s.alertSync == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "device alert sync incomplete; retry scheduled", map[string]int{"raised": 0})
	}
	raised, err := s.alertSync.Batch(r.Context())
	data := map[string]int{"raised": raised}
	if err != nil {
		slog.Warn("设备告警同步未完成", "error", err)
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "device alert sync incomplete; retry scheduled", data)
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", data)
}

func (s *Service) handleDiagnostics(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	snap := diagnostics.CollectCentralSnapshot(ctx, s.db, s.scanners)
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", snap)
}

func (s *Service) handleWorkerStreams(r *web.Request) *web.Response {
	reqID := httpapi.RequestIDFromContext(r.Context())
	if s.stream == nil {
		return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "stream 状态暂时不可读", nil)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	pending := make(map[string]int64, len(workerStreams))
	for _, name := range workerStreams {
		length, err := s.stream.XLen(ctx, name).Result()
		if err != nil {
			return httpapi.WebRespond(reqID, http.StatusServiceUnavailable, 5003, "stream 状态暂时不可读", nil)
		}
		pending[name] = length
	}
	return httpapi.WebRespond(reqID, http.StatusOK, 0, "ok", map[string]any{
		"pending":    pending,
		"checked_at": time.Now().UTC(),
	})
}

func parseUnsignedDecimal(val string) (uint64, bool) {
	if val == "" {
		return 0, false
	}
	for i := 0; i < len(val); i++ {
		if val[i] < '0' || val[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(val, 10, 64)
	return n, err == nil
}
