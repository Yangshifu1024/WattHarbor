// Package migrations 执行仓库现有 Goose SQL 的 Up 段，并保持与原有 goose_db_version 账本完全兼容。
package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"wattharbor/internal/platform/mysql"
)

// Selection 表示要执行迁移的目标数据库布局。
type Selection string

const (
	// SelectionAll 依次迁移开发环境的 gateway_db、central_db 与 worker_db 三个库。
	SelectionAll Selection = "all"
	// SelectionGateway 仅迁移 gateway_db。
	SelectionGateway Selection = "gateway_db"
	// SelectionCentral 仅迁移 central_db。
	SelectionCentral Selection = "central_db"
	// SelectionWorker 仅迁移 worker_db。
	SelectionWorker Selection = "worker_db"
	// SelectionUnified 迁移生产环境单库 wattharbor。
	SelectionUnified Selection = "unified"
)

// ParseSelection 校验并转换命令行或配置传入的迁移范围选项。
func ParseSelection(raw string) (Selection, error) {
	switch Selection(strings.TrimSpace(raw)) {
	case SelectionAll:
		return SelectionAll, nil
	case SelectionGateway:
		return SelectionGateway, nil
	case SelectionCentral:
		return SelectionCentral, nil
	case SelectionWorker:
		return SelectionWorker, nil
	case SelectionUnified:
		return SelectionUnified, nil
	default:
		return "", fmt.Errorf("未知迁移目标 %q，可选值: all, gateway_db, central_db, worker_db, unified", raw)
	}
}

type stepKind uint8

const (
	stepInit stepKind = iota
	stepUnifiedGateway
	stepInvoiceIndex
	stepCouponCheckout
	stepOrderStatusSplit
)

// Step 描述单个迁移 SQL 步骤及其所在相对路径。
type Step struct {
	kind stepKind
	path string
}

// Target 描述一个目标数据库及其顺序迁移计划。
type Target struct {
	Schema string
	EnvVar string
	Steps  []Step
}

// Plan 返回指定 Selection 对应的目标数据库迁移计划列表。
func Plan(sel Selection) ([]Target, error) {
	gateway := Target{
		Schema: "gateway_db",
		EnvVar: "DATABASE_URL_GATEWAY",
		Steps: []Step{
			{kind: stepInit, path: "gateway_db/0001_init.sql"},
		},
	}
	central := Target{
		Schema: "central_db",
		EnvVar: "DATABASE_URL_CENTRAL",
		Steps: []Step{
			{kind: stepInit, path: "central_db/0001_init.sql"},
			{kind: stepInvoiceIndex, path: "central_db/0002_invoice_active_unique.sql"},
			{kind: stepCouponCheckout, path: "central_db/0003_coupon_checkout.sql"},
			{kind: stepOrderStatusSplit, path: "central_db/0004_split_order_status.sql"},
			{kind: stepInit, path: "central_db/0005_grant_role_assignments.sql"},
		},
	}
	worker := Target{
		Schema: "worker_db",
		EnvVar: "DATABASE_URL_WORKER",
		Steps: []Step{
			{kind: stepInit, path: "worker_db/0001_init.sql"},
		},
	}
	unified := Target{
		Schema: "wattharbor",
		EnvVar: "DATABASE_URL",
		Steps: []Step{
			{kind: stepInit, path: "central_db/0001_init.sql"},
			{kind: stepUnifiedGateway, path: "gateway_db/0001_init.sql"},
			{kind: stepInit, path: "worker_db/0001_init.sql"},
			{kind: stepInvoiceIndex, path: "central_db/0002_invoice_active_unique.sql"},
			{kind: stepCouponCheckout, path: "central_db/0003_coupon_checkout.sql"},
			{kind: stepOrderStatusSplit, path: "central_db/0004_split_order_status.sql"},
			{kind: stepInit, path: "central_db/0005_grant_role_assignments.sql"},
		},
	}
	switch sel {
	case SelectionAll:
		return []Target{gateway, central, worker}, nil
	case SelectionGateway:
		return []Target{gateway}, nil
	case SelectionCentral:
		return []Target{central}, nil
	case SelectionWorker:
		return []Target{worker}, nil
	case SelectionUnified:
		return []Target{unified}, nil
	default:
		return nil, fmt.Errorf("不支持的迁移选择: %s", sel)
	}
}

// SQL 解析迁移文件 Up 段（不含 Down 回滚段）；单库模式下将 Gateway 的 event_outbox 重命名为 gateway_event_outbox。
func (s Step) SQL(fsys fs.FS) (string, error) {
	rawBytes, err := fs.ReadFile(fsys, s.path)
	if err != nil {
		return "", fmt.Errorf("读取迁移文件 %s 失败: %w", s.path, err)
	}
	source := strings.ReplaceAll(string(rawBytes), "\r\n", "\n")
	_, body, ok := strings.Cut(source, "-- +goose Up\n")
	if !ok {
		return "", fmt.Errorf("迁移 SQL %s 缺少 Up 段", s.path)
	}
	up, _, hasDown := strings.Cut(body, "-- +goose Down\n")
	if !hasDown {
		return "", fmt.Errorf("迁移 SQL %s 缺少 Down 边界", s.path)
	}
	if strings.TrimSpace(up) == "" || strings.Contains(up, "-- +goose") {
		return "", fmt.Errorf("迁移 %s Up 段使用了未支持的 Goose 指令", s.path)
	}
	if s.kind == stepUnifiedGateway {
		if strings.Count(up, "CREATE TABLE `event_outbox`") != 1 {
			return "", errors.New("Gateway Outbox 迁移定义发生变化")
		}
		return strings.ReplaceAll(up, "`event_outbox`", "`gateway_event_outbox`"), nil
	}
	return up, nil
}

// DefaultMigrationsDir 从当前工作目录向上查找包含 migrations 或 backend/migrations 的路径；未找到时返回空串。
func DefaultMigrationsDir() string {
	for _, candidate := range []string{
		"migrations",
		"backend/migrations",
		"../backend/migrations",
		"../../backend/migrations",
		"/opt/wattharbor/migrations",
	} {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			if abs, absErr := filepath.Abs(candidate); absErr == nil {
				return abs
			}
			return candidate
		}
	}
	return ""
}

// Run 按目标布局从环境变量读取数据库 URL，持有 MySQL 迁移锁后顺序执行尚未应用的迁移脚本。
func Run(ctx context.Context, sel Selection, caPath, migrationsDir string) error {
	if migrationsDir == "" {
		migrationsDir = DefaultMigrationsDir()
	}
	if migrationsDir == "" {
		return errors.New("找不到迁移 SQL 目录，请通过 --migrations-dir 指定")
	}
	fsys := os.DirFS(migrationsDir)
	targets, err := Plan(sel)
	if err != nil {
		return err
	}
	type binding struct {
		target Target
		url    string
	}
	var bindings []binding
	for _, t := range targets {
		dsn := strings.TrimSpace(os.Getenv(t.EnvVar))
		if dsn == "" {
			return fmt.Errorf("缺少环境变量 %s", t.EnvVar)
		}
		bindings = append(bindings, binding{target: t, url: dsn})
	}
	for _, item := range bindings {
		runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		err := migrateTarget(runCtx, fsys, item.target, item.url, caPath)
		cancel()
		if err != nil {
			return fmt.Errorf("%s 迁移失败: %w", item.target.Schema, err)
		}
		fmt.Printf("%s 迁移已完成\n", item.target.Schema)
	}
	return nil
}

func migrateTarget(ctx context.Context, fsys fs.FS, target Target, dsn, caPath string) error {
	db, err := mysql.ConnectForMigration(ctx, dsn, caPath)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("获取迁移物理连接失败: %w", err)
	}
	// 关闭物理连接即自动释放会话级 GET_LOCK，即使上一步发生上下文取消也不归还池中。
	defer func() { _ = conn.Close() }()

	var selected sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&selected); err != nil {
		return fmt.Errorf("查询当前数据库名失败: %w", err)
	}
	if !selected.Valid || selected.String != target.Schema {
		return fmt.Errorf("数据库 URL 指向 %q，预期 %q", selected.String, target.Schema)
	}

	var acquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(CONCAT('wattharbor:migrate:', DATABASE()), 5)").Scan(&acquired); err != nil {
		return fmt.Errorf("申请迁移锁失败: %w", err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		return errors.New("无法取得数据库迁移锁")
	}

	return migrateLocked(ctx, conn, fsys, target)
}

type historyEntry struct {
	version int64
	applied bool
}

func migrateLocked(ctx context.Context, conn *sql.Conn, fsys fs.FS, target Target) error {
	plans := make([]string, 0, len(target.Steps))
	for _, step := range target.Steps {
		sqlText, err := step.SQL(fsys)
		if err != nil {
			return err
		}
		plans = append(plans, sqlText)
	}

	tables, err := listTables(ctx, conn)
	if err != nil {
		return err
	}
	ledgerExists := slices.Contains(tables, "goose_db_version")
	if !ledgerExists && len(tables) > 0 {
		return errors.New("目标库有业务表但缺少 Goose 迁移记录")
	}

	var history []historyEntry
	if ledgerExists {
		rows, err := conn.QueryContext(ctx, "SELECT version_id, is_applied FROM goose_db_version ORDER BY id DESC")
		if err != nil {
			return fmt.Errorf("读取 goose_db_version 失败: %w", err)
		}
		for rows.Next() {
			var h historyEntry
			if scanErr := rows.Scan(&h.version, &h.applied); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			history = append(history, h)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}

	current := 0
	if len(history) == 0 {
		for _, name := range tables {
			if name != "goose_db_version" {
				return errors.New("目标库有业务表但 Goose 账本为空")
			}
		}
	} else {
		current, err = CurrentVersion(history, len(plans))
		if err != nil {
			return err
		}
	}

	if err := verifySchema(ctx, conn, target, tables, plans, current); err != nil {
		return err
	}

	if !ledgerExists {
		if _, err := conn.ExecContext(ctx,
			"CREATE TABLE goose_db_version (id bigint(20) unsigned NOT NULL AUTO_INCREMENT, version_id bigint NOT NULL, is_applied boolean NOT NULL, tstamp datetime NULL DEFAULT CURRENT_TIMESTAMP, PRIMARY KEY(id))",
		); err != nil {
			return fmt.Errorf("创建 goose_db_version 表失败: %w", err)
		}
	}
	if len(history) == 0 {
		if _, err := conn.ExecContext(ctx, "INSERT INTO goose_db_version (version_id, is_applied) VALUES (0, TRUE)"); err != nil {
			return fmt.Errorf("写入 Goose 初始版本 0 失败: %w", err)
		}
	}

	for idx := current; idx < len(plans); idx++ {
		version := int64(idx + 1)
		if err := applyStep(ctx, conn, version, plans[idx]); err != nil {
			return fmt.Errorf("执行 Goose 版本 %d 失败（须先核对实际结构）: %w", version, err)
		}
	}
	return nil
}

// CurrentVersion 按 ID 倒序核对每个版本号最后一次状态，拦截负数中断记录、未知版本与断号。
func CurrentVersion(history []historyEntry, totalSteps int) (int, error) {
	versions := make(map[int]bool)
	for _, h := range history {
		if h.version < 0 {
			return 0, fmt.Errorf("Goose 版本 %d 上次执行未完成，须核对实际结构和备份", -h.version)
		}
		v := int(h.version)
		if v > totalSteps {
			return 0, fmt.Errorf("未知 Goose 版本 %d", v)
		}
		if _, seen := versions[v]; !seen {
			versions[v] = h.applied
		}
	}
	if !versions[0] {
		return 0, errors.New("Goose 账本缺少版本 0")
	}
	current := 0
	for v := totalSteps; v >= 1; v-- {
		if versions[v] {
			current = v
			break
		}
	}
	for v := 1; v <= current; v++ {
		if !versions[v] {
			return 0, errors.New("Goose 版本历史不完整")
		}
	}
	return current, nil
}

func applyStep(ctx context.Context, conn *sql.Conn, version int64, sqlText string) error {
	res, err := conn.ExecContext(ctx, "INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, TRUE)", -version)
	if err != nil {
		return err
	}
	guardID, err := res.LastInsertId()
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, sqlText); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	upd, err := tx.ExecContext(ctx,
		"UPDATE goose_db_version SET version_id = ?, tstamp = CURRENT_TIMESTAMP WHERE id = ? AND version_id = ?",
		version, guardID, -version,
	)
	if err != nil {
		return err
	}
	affected, err := upd.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return errors.New("迁移执行标记已变化")
	}
	return tx.Commit()
}

func verifySchema(ctx context.Context, conn *sql.Conn, target Target, tables, plans []string, current int) error {
	for idx, step := range target.Steps {
		applied := idx < current
		switch step.kind {
		case stepInvoiceIndex:
			cols, err := indexColumns(ctx, conn, "invoice_request", "uk_invoice_active")
			if err != nil {
				return err
			}
			compatible := len(cols) == 2 &&
				cols[0].name == "biz_type" && cols[0].nonUnique == 0 &&
				cols[1].name == "biz_id" && cols[1].nonUnique == 0
			if (applied && !compatible) || (!applied && len(cols) > 0) {
				return errors.New("发票唯一索引与 Goose 版本记录不一致")
			}
		case stepCouponCheckout:
			reserved, err := columnPresent(ctx, conn, "coupon_grant", "reserved_intent_id")
			if err != nil {
				return err
			}
			activeIdx, err := indexColumns(ctx, conn, "charge_payment_intent", "uk_active_coupon_grant")
			if err != nil {
				return err
			}
			redemptionIdx, err := indexColumns(ctx, conn, "coupon_redemption", "uk_coupon_redemption_biz")
			if err != nil {
				return err
			}
			var enumType sql.NullString
			if err := conn.QueryRowContext(ctx,
				"SELECT column_type FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'coupon_grant' AND column_name = 'status'",
			).Scan(&enumType); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			present := reserved && len(activeIdx) > 0 && len(redemptionIdx) > 0 && strings.Contains(enumType.String, "reserved")
			absent := !reserved && len(activeIdx) == 0 && len(redemptionIdx) == 0 && !strings.Contains(enumType.String, "reserved")
			if (applied && !present) || (!applied && !absent) {
				return errors.New("优惠券下单预占与 Goose 版本记录不一致")
			}
		case stepOrderStatusSplit:
			hasOrderTable := slices.Contains(tables, "charge_order")
			hasStatus, err := columnPresent(ctx, conn, "charge_order", "status")
			if err != nil {
				return err
			}
			var colType, colExtra sql.NullString
			err = conn.QueryRowContext(ctx,
				"SELECT column_type, extra FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'charge_order' AND column_name = 'business_status'",
			).Scan(&colType, &colExtra)
			hasBusinessCol := err == nil
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			ongoingIdx, err := indexColumns(ctx, conn, "charge_order", "idx_user_ongoing")
			if err != nil {
				return err
			}
			present := hasOrderTable && !hasStatus && hasBusinessCol &&
				strings.Contains(colType.String, "'failed'") &&
				strings.Contains(colType.String, "'cancelled'") &&
				!strings.Contains(strings.ToUpper(colExtra.String), "GENERATED") &&
				len(ongoingIdx) == 4 &&
				ongoingIdx[0].match("user_id", 1) &&
				ongoingIdx[1].match("deleted_at", 1) &&
				ongoingIdx[2].match("business_status", 1) &&
				ongoingIdx[3].match("id", 1)
			absent := !hasOrderTable || (hasStatus && hasBusinessCol &&
				strings.Contains(strings.ToUpper(colExtra.String), "GENERATED") &&
				len(ongoingIdx) == 4 &&
				ongoingIdx[0].match("user_id", 1) &&
				ongoingIdx[1].match("deleted_at", 1) &&
				ongoingIdx[2].match("status", 1) &&
				ongoingIdx[3].match("id", 1))
			if (applied && !present) || (!applied && !absent) {
				return errors.New("充电订单业务状态拆分与 Goose 版本记录不一致")
			}
		default:
			for _, line := range strings.Split(plans[idx], "\n") {
				trimmed := strings.TrimSpace(line)
				rest, ok := strings.CutPrefix(trimmed, "CREATE TABLE `")
				if !ok {
					continue
				}
				tableName, _, ok := strings.Cut(rest, "`")
				if !ok {
					continue
				}
				exists := slices.Contains(tables, tableName)
				if exists != applied {
					return fmt.Errorf("表 %s 与 Goose 版本记录不一致", tableName)
				}
			}
		}
	}
	return nil
}

func listTables(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE()")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func columnPresent(ctx context.Context, conn *sql.Conn, table, column string) (bool, error) {
	var count int64
	err := conn.QueryRowContext(ctx,
		"SELECT CAST(COUNT(*) AS SIGNED) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?",
		table, column,
	).Scan(&count)
	return count == 1, err
}

type indexColumn struct {
	name      string
	nonUnique int64
}

func (c indexColumn) match(name string, nonUnique int64) bool {
	return c.name == name && c.nonUnique == nonUnique
}

func indexColumns(ctx context.Context, conn *sql.Conn, table, index string) ([]indexColumn, error) {
	rows, err := conn.QueryContext(ctx,
		"SELECT column_name, CAST(non_unique AS SIGNED) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ? ORDER BY seq_in_index",
		table, index,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cols []indexColumn
	for rows.Next() {
		var col sql.NullString
		var nonUnique int64
		if err := rows.Scan(&col, &nonUnique); err != nil {
			return nil, err
		}
		cols = append(cols, indexColumn{name: col.String, nonUnique: nonUnique})
	}
	return cols, rows.Err()
}
