package adminapi

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/web"

	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/domain/identity/scope"
	"wattharbor/internal/platform/mysql"
)

func (s *Service) currentDataScope(r *web.Request) (scope.DataScope, *web.Response) {
	profile, _, err := s.currentAuth(r)
	if err != nil {
		return scope.DataScope{}, respondAuthFailure(r, err)
	}
	ds, err := scope.Read(r.Context(), s.db, profile.ID)
	if err != nil {
		return scope.DataScope{}, web.Fail(storageUnavailableError())
	}
	return ds, nil
}

// scopedAdminMutation 在同一事务中复核当前角色、权限和数据范围，再调用领域写入。
func (s *Service) scopedAdminMutation(r *web.Request, profile *identity.AdminProfile, perm rbac.Permission,
	write func(context.Context, *identity.AdminProfile, scope.DataScope) error,
) error {
	ctx, err := mysql.EnsureContext(r, s.db)
	if err != nil {
		return err
	}
	return db.Transaction(mysql.ReadCommitted(ctx), func(ctx context.Context) error {
		current, err := identity.LockManagementProfileCtx(ctx, profile, perm)
		if err != nil {
			return lockedProfileError(err)
		}
		ds, err := scope.LockCtx(ctx, current.ID)
		if err != nil {
			return err
		}
		return write(ctx, current, ds)
	})
}
