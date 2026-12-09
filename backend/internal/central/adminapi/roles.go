package adminapi

import (
	"context"
	"log/slog"
	"net/http"

	"go.laravel.com/web"

	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/platform/httpx"
)

type roleListItem struct {
	ID          uint64   `json:"id"`
	Code        string   `json:"code"`
	Name        string   `json:"name"`
	Description *string  `json:"description"`
	IsBuiltin   bool     `json:"is_builtin"`
	ActiveCode  *string  `json:"active_code"`
	Permissions []string `json:"permissions"`
	UserCount   int64    `json:"user_count"`
}

// handleRolesList 返回由 shipfastlabs/grant 静态枚举定义的内置角色只读矩阵及数据库实时绑定人数。
// 后台采用静态 Go 枚举角色模型（shipfastlabs/grant），不支持运行时自定义角色，因此不注册写接口（POST/PUT/DELETE），由 405 中间件统一拦截。
func (s *Service) handleRolesList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermAdminUserRead); err != nil {
		return respondAuthFailure(r, err)
	}
	items, err := s.readStaticRoles(r.Context())
	if err != nil {
		slog.Warn("后台角色列表读取失败", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}
	return httpx.OK(r, map[string]any{"items": items})
}

func (s *Service) readStaticRoles(ctx context.Context) ([]roleListItem, error) {
	type dbRoleMeta struct {
		id        uint64
		userCount int64
	}
	dbMeta := make(map[string]dbRoleMeta)
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT r.id, r.code,
		 (SELECT COUNT(*) FROM admin_user a WHERE a.role_id = r.id AND a.deleted_at IS NULL) AS user_count
		 FROM role r WHERE r.deleted_at IS NULL ORDER BY r.id`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id uint64
		var code string
		var cnt int64
		if err := rows.Scan(&id, &code, &cnt); err != nil {
			return nil, err
		}
		dbMeta[code] = dbRoleMeta{id: id, userCount: cnt}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	catalog := rbac.RoleCatalog()
	items := make([]roleListItem, 0, len(catalog))
	for idx, meta := range catalog {
		code := string(meta.Code)
		id := uint64(idx + 1)
		var userCount int64
		if m, ok := dbMeta[code]; ok {
			id = m.id
			userCount = m.userCount
		}
		var desc *string
		if meta.Description != "" {
			d := meta.Description
			desc = &d
		}
		activeCode := code
		items = append(items, roleListItem{
			ID:          id,
			Code:        code,
			Name:        meta.Name,
			Description: desc,
			IsBuiltin:   meta.IsBuiltin,
			ActiveCode:  &activeCode,
			Permissions: rbac.PermissionCodes(meta.Code),
			UserCount:   userCount,
		})
	}
	return items, nil
}

// handlePermissionsList 返回 shipfastlabs/grant 静态权限字典，保留与历史前端一致的模块归类。
func (s *Service) handlePermissionsList(r *web.Request) *web.Response {
	if _, err := s.requirePermission(r, rbac.PermAdminUserRead); err != nil {
		return respondAuthFailure(r, err)
	}
	return httpx.OK(r, map[string]any{"items": rbac.PermissionCatalog()})
}
