package adminapi

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.laravel.com/web"

	"wattharbor/internal/domain/export"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/kit/paging"
	"wattharbor/internal/platform/httpx"
)

func (s *Service) handleExportsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermFinanceRead); err != nil {
		return respondAuthFailure(r, err)
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return httpx.Invalid(r, err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keyword, _ := paging.QueryFirst(raw, "keyword")
	if utf8.RuneCountInString(strings.TrimSpace(keyword)) > 128 {
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	switch status {
	case "", "pending", "running", "completed", "failed", "expired":
	default:
		return httpx.Invalid(r, "关键词过长或状态无效")
	}
	items, total, err := export.ListTasks(r.Context(), s.db, page, status)
	if err != nil {
		return respondExportStorageError(r, err)
	}
	return httpx.OK(r, map[string]any{
		"items":     items,
		"total":     total,
		"page":      page.Number,
		"page_size": page.Size,
	})
}

func (s *Service) handleExportsDetail(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermFinanceRead); err != nil {
		return respondAuthFailure(r, err)
	}
	id, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	task, err := export.GetTaskByID(r.Context(), s.db, id, false)
	if err != nil {
		return respondExportStorageError(r, err)
	}
	return httpx.OK(r, task)
}

func (s *Service) handleExportsResources(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermExportCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondExportStorageError(r, err)
	}
	items := make([]string, 0, len(export.AllResources))
	for i := range export.AllResources {
		res := export.AllResources[i]
		if profile.Permits(string(res.Permission)) && (res.Name != "bills" || ds.Unrestricted) {
			items = append(items, res.Name)
		}
	}
	return httpx.OK(r, map[string]any{
		"items":    items,
		"formats":  []string{"csv", "xlsx"},
		"max_rows": export.MaxRows,
	})
}

func (s *Service) handleExportsCreate(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermExportCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	in, badMsg := decodeStrictJSON[export.CreateRequest](r, false)
	if badMsg != "" {
		return httpx.Invalid(r, badMsg)
	}
	parsedUUID, uErr := uuid.Parse(in.RequestID)
	if uErr != nil || len(in.RequestID) != 36 {
		return httpx.Invalid(r, "请提供 UUID 格式的请求号")
	}
	res, ok := export.FindResource(in.Resource)
	if !ok {
		return httpx.Invalid(r, "不支持的导出资源")
	}
	if in.Format == "" {
		in.Format = "csv"
	}
	if in.Format != "csv" && in.Format != "xlsx" {
		return httpx.Invalid(r, "导出格式无效")
	}
	if res.Name == "bills" {
		if _, _, validPeriod := export.ParseBillPeriod(in.Filter); !validPeriod {
			return httpx.Invalid(r, "账单导出需提供不超过 31 天的 from/to 日期")
		}
	}

	taskNo := "EXP" + strings.ToUpper(hex.EncodeToString(parsedUUID[:]))
	summary, err := export.CreateAndRun(
		r.Context(),
		s.db,
		s.exportDir,
		profile,
		s.clientIP(r),
		httpx.RequestID(r),
		taskNo,
		in,
		res,
	)
	if err != nil {
		return respondExportError(r, err)
	}
	return httpx.OK(r, summary)
}

func (s *Service) handleExportsDownload(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermExportCreate)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	id, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return httpx.Invalid(r, "ID 必须为正整数")
	}
	opened, err := export.OpenForDownload(r.Context(), s.db, s.exportDir, profile, id)
	if err != nil {
		return respondExportError(r, err)
	}
	return serveExportArtifact(r, opened)
}

func serveExportArtifact(r *web.Request, opened *export.OpenedArtifact) *web.Response {
	if opened == nil || opened.File == nil {
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { _ = opened.File.Close() }()
		w.Header().Set("Content-Type", opened.Mime)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, opened.Name))
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, req, opened.Name, opened.Modified, opened.File)
	}))(r)
}

func respondExportStorageError(r *web.Request, err error) *web.Response {
	if errors.Is(err, sql.ErrNoRows) {
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	}
	slog.Warn("导出任务暂不可读", "error", err)
	return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
}

func respondExportError(r *web.Request, err error) *web.Response {
	var fErr *export.ForbiddenError
	var stErr *export.StateError
	switch {
	case errors.Is(err, identity.ErrPermission):
		return httpx.Error(r, http.StatusForbidden, 1003, "没有导出该资源的权限")
	case errors.Is(err, identity.ErrCredentials), errors.Is(err, identity.ErrLocked):
		return respondAuthFailure(r, err)
	case errors.As(err, &fErr):
		return httpx.Error(r, http.StatusForbidden, 1003, fErr.Message)
	case errors.As(err, &stErr):
		return httpx.Error(r, http.StatusConflict, 2009, stErr.Message)
	case errors.Is(err, export.ErrConflict):
		return httpx.Error(r, http.StatusConflict, 2009, err.Error())
	case errors.Is(err, export.ErrInvalidArtifact):
		return httpx.Error(r, http.StatusConflict, 2009, err.Error())
	case errors.Is(err, export.ErrExpired):
		return httpx.Error(r, http.StatusGone, 1007, err.Error())
	case errors.Is(err, sql.ErrNoRows):
		return httpx.Error(r, http.StatusNotFound, 1004, "记录不存在或已删除")
	default:
		slog.Warn("导出任务执行或下载失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
}
