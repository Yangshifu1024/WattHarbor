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
	"wattharbor/internal/platform/mysql"
)

func (s *Service) exportReader(r *web.Request) (*identity.AdminProfile, *web.Response) {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return nil, respondAuthFailure(r, err)
	}
	if !profile.Permits(string(rbac.PermExportCreate)) && !profile.Permits(string(rbac.PermFinanceRead)) {
		return nil, respondAuthFailure(r, identity.ErrPermission)
	}
	return profile, nil
}

func (s *Service) handleExportsList(r *web.Request) *web.Response {
	profile, denied := s.exportReader(r)
	if denied != nil {
		return denied
	}
	raw := r.Request.URL.RawQuery
	page, err := paging.ReadLimit(raw, 20, 1_000_000)
	if err != nil {
		return failInvalid(err.Error())
	}
	status, _ := paging.QueryFirst(raw, "status")
	keyword, _ := paging.QueryFirst(raw, "keyword")
	if utf8.RuneCountInString(strings.TrimSpace(keyword)) > 128 {
		return failInvalid("关键词过长或状态无效")
	}
	switch status {
	case "", "pending", "running", "completed", "failed", "expired":
	default:
		return failInvalid("关键词过长或状态无效")
	}
	items, total, err := export.ListTasks(r.Context(), s.db, page, status, strings.TrimSpace(keyword), profile)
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
	profile, denied := s.exportReader(r)
	if denied != nil {
		return denied
	}
	id, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	ctx, err := mysql.EnsureContext(r.Context(), s.db)
	if err != nil {
		return respondExportStorageError(r, err)
	}
	task, err := export.GetTaskByIDCtx(ctx, id, false)
	if err != nil {
		return respondExportStorageError(r, err)
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return respondExportStorageError(r, err)
	}
	if !export.TaskVisible(task, profile, ds) {
		return web.Fail(notFoundError())
	}
	return httpx.OK(r, task)
}

func (s *Service) handleExportsResources(r *web.Request) *web.Response {
	profile, _, err := s.currentAuth(r)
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
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	in, err := httpx.ValidateStrict[export.CreateRequest](r, r.Limits().Body, false)
	if err != nil {
		return web.Fail(err)
	}
	parsedUUID, uErr := uuid.Parse(in.RequestID)
	if uErr != nil || len(in.RequestID) != 36 {
		return failInvalid("请提供 UUID 格式的请求号")
	}
	res, ok := export.FindResource(in.Resource)
	if !ok {
		return failInvalid("不支持的导出资源")
	}
	if in.Format == "" {
		in.Format = "csv"
	}
	if in.Format != "csv" && in.Format != "xlsx" {
		return failInvalid("导出格式无效")
	}
	if res.Name == "bills" {
		if _, _, validPeriod := export.ParseBillPeriod(in.Filter); !validPeriod {
			return failInvalid("账单导出需提供不超过 31 天的 from/to 日期")
		}
	} else if _, _, rangeErr := export.ParseIDRange(in.Filter); rangeErr != nil {
		return failInvalid(rangeErr.Error())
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
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	id, ok := httpx.PathPositiveUint64(r, "id")
	if !ok {
		return failInvalid("ID 必须为正整数")
	}
	opened, err := export.OpenForDownload(r.Context(), s.db, s.exportDir, profile, id)
	if err != nil {
		return respondExportError(r, err)
	}
	return serveExportArtifact(r, opened)
}

func serveExportArtifact(r *web.Request, opened *export.OpenedArtifact) *web.Response {
	if opened == nil || opened.File == nil {
		return web.Fail(storageUnavailableError())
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

func respondExportStorageError(_ *web.Request, err error) *web.Response {
	if errors.Is(err, sql.ErrNoRows) {
		return web.Fail(notFoundError())
	}
	slog.Warn("导出任务暂不可读", "error", err)
	return web.Fail(storageUnavailableError())
}

func respondExportError(r *web.Request, err error) *web.Response {
	var fErr *export.ForbiddenError
	var stErr *export.StateError
	switch {
	case errors.Is(err, identity.ErrPermission):
		return failAPI(http.StatusForbidden, 1003, "没有导出该资源的权限")
	case errors.Is(err, identity.ErrCredentials), errors.Is(err, identity.ErrLocked):
		return respondAuthFailure(r, err)
	case errors.As(err, &fErr):
		return failAPI(http.StatusForbidden, 1003, fErr.Message)
	case errors.As(err, &stErr):
		return failAPI(http.StatusConflict, 2009, stErr.Message)
	case errors.Is(err, export.ErrConflict):
		return failAPI(http.StatusConflict, 2009, err.Error())
	case errors.Is(err, export.ErrInvalidArtifact):
		return failAPI(http.StatusConflict, 2009, err.Error())
	case errors.Is(err, export.ErrExpired):
		return failAPI(http.StatusGone, 1007, err.Error())
	case errors.Is(err, sql.ErrNoRows):
		return web.Fail(notFoundError())
	default:
		slog.Warn("导出任务执行或下载失败", "error", err)
		return web.Fail(storageUnavailableError())
	}
}
