package adminapi

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"go.laravel.com/web"

	"wattharbor/internal/domain/audit"
	"wattharbor/internal/domain/identity"
	"wattharbor/internal/domain/identity/rbac"
	"wattharbor/internal/platform/diagnostics"
	"wattharbor/internal/platform/httpx"
	"wattharbor/internal/platform/mysql"
	"wattharbor/internal/platform/serviceclient"
)

func (s *Service) handleDiagnosticsRead(r *web.Request) *web.Response {
	profile, err := s.requirePermission(r, rbac.PermAuditRead)
	if err != nil {
		return respondAuthFailure(r, err)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	ip := s.clientIP(r)
	if err := s.recordDiagnosticsAudit(ctx, profile, ip, httpx.RequestID(r)); err != nil {
		slog.Warn("运行诊断审计未保存", "error", err)
		return httpx.Error(r, http.StatusServiceUnavailable, 5003, "数据暂时无法读取或保存，请稍后重试")
	}

	var localSnap diagnostics.SnapshotPayload
	var remoteSnap *diagnostics.SnapshotPayload
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		localSnap = LocalDiagnosticsSnapshot(ctx, s.db, s.scanners)
	}()
	go func() {
		defer wg.Done()
		remoteSnap = fetchGatewayDiagnostics(ctx, s.gateway)
	}()
	wg.Wait()

	prefixedScanners := make(map[string]diagnostics.TaskStatus, len(localSnap.Scanners))
	for name, st := range localSnap.Scanners {
		prefixedScanners["worker."+name] = st
	}
	localSnap.Scanners = prefixedScanners

	if remoteSnap != nil {
		for name, st := range remoteSnap.Scanners {
			localSnap.Scanners["gateway."+name] = st
		}
		for name, depth := range remoteSnap.Queues {
			localSnap.Queues[name] = depth
		}
		localSnap.Unavailable = append(localSnap.Unavailable, remoteSnap.Unavailable...)
	} else {
		localSnap.Unavailable = append(localSnap.Unavailable, "gateway")
	}

	return httpx.OK(r, localSnap)
}

func (s *Service) recordDiagnosticsAudit(ctx context.Context, profile *identity.AdminProfile, ip, reqID string) error {
	tx, err := mysql.BeginReadCommitted(ctx, s.db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := audit.Append(ctx, tx, audit.Actor{
		ID:       profile.ID,
		Username: profile.Username,
		ClientIP: ip,
	}, audit.Change{
		Module:    "diagnostics",
		Action:    "read",
		TargetID:  0,
		RequestID: reqID,
		Before:    nil,
		After:     nil,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// LocalDiagnosticsSnapshot 并发采集 Central/Worker 扫描器状态及五类有界队列积压深度。
func LocalDiagnosticsSnapshot(ctx context.Context, db *sql.DB, scanners *diagnostics.Scanners) diagnostics.SnapshotPayload {
	return diagnostics.CollectCentralSnapshot(ctx, db, scanners)
}

func fetchGatewayDiagnostics(ctx context.Context, gw *serviceclient.Client) *diagnostics.SnapshotPayload {
	if gw == nil {
		return nil
	}
	payload, err := serviceclient.DoJSON[diagnostics.SnapshotPayload](ctx, gw, http.MethodGet, []string{"api", "v1", "internal", "diagnostics"}, nil, nil)
	if err != nil {
		return nil
	}
	return &payload
}
