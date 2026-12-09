package dbops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"wattharbor/internal/platform/mysql"
)

var (
	partitionExprPattern = regexp.MustCompile(`(?i)^to_days\(` + "`?" + `created_month` + "`?" + `\)$`)
	throughMonthPattern  = regexp.MustCompile(`^\d{4}-\d{2}$`)
	partitionTables      = []string{
		"charge_order",
		"payment_order",
		"refund_record",
		"wallet_txn",
		"audit_log",
		"alert_event",
		"fee_calculation",
		"device_session",
		"task_execution_log",
	}
)

// PartitionOptions 描述 `central maintain-partitions` 命令的执行参数。
type PartitionOptions struct {
	DatabaseURL string
	MySQLCAPath string
	Through     string
	Apply       bool
	Now         func() time.Time
	Stdout      io.Writer
}

// PartitionEntity 描述 information_schema.partitions 的单行元数据。
type PartitionEntity struct {
	Name        string
	Description string
	Expression  string
}

// ParseThroughMonth 解析可选目标月份（YYYY-MM），为空时默认向后规划 12 个月，上限为当前年加 5 年。
func ParseThroughMonth(raw string, now time.Time) (time.Time, error) {
	utcNow := now.UTC()
	if raw == "" {
		return time.Date(utcNow.Year(), utcNow.Month()+12, 1, 0, 0, 0, 0, time.UTC), nil
	}
	if !throughMonthPattern.MatchString(raw) {
		return time.Time{}, fmt.Errorf("无效的目标月份格式（期望 YYYY-MM）: %s", raw)
	}
	parsed, err := time.Parse("2006-01", raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("无效的目标月份: %w", err)
	}
	through := time.Date(parsed.Year(), parsed.Month(), 1, 0, 0, 0, 0, time.UTC)
	if through.Year() > utcNow.Year()+5 {
		return time.Time{}, errors.New("最多提前扩展 5 年")
	}
	return through, nil
}

// PlanPartitionAdditions 校验目标表分区结构是否符合白名单，并生成需要从 p_max 拆分出的月分区定义列表。
func PlanPartitionAdditions(existing []PartitionEntity, boundaryDate, through time.Time) ([]string, error) {
	if len(existing) < 2 {
		return nil, errors.New("缺少预期分区")
	}
	for _, part := range existing {
		if part.Name == "" || strings.EqualFold(part.Name, "NULL") {
			return nil, errors.New("缺少预期分区")
		}
	}
	last := existing[len(existing)-1]
	if last.Name != "p_max" || last.Description != "MAXVALUE" || !partitionExprPattern.MatchString(existing[0].Expression) {
		return nil, errors.New("分区设计不符合白名单")
	}
	if boundaryDate.UTC().Day() != 1 {
		return nil, errors.New("分区边界必须为月首")
	}

	seen := make(map[string]struct{}, len(existing))
	for _, part := range existing {
		seen[part.Name] = struct{}{}
	}

	start := time.Date(boundaryDate.UTC().Year(), boundaryDate.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(through.UTC().Year(), through.UTC().Month(), 1, 0, 0, 0, 0, time.UTC)
	var additions []string
	for month := start; !month.After(end); month = month.AddDate(0, 1, 0) {
		name := fmt.Sprintf("p_%04dm%02d", month.Year(), int(month.Month()))
		if _, exists := seen[name]; exists {
			return nil, fmt.Errorf("分区名称已存在: %s", name)
		}
		next := month.AddDate(0, 1, 0).Format("2006-01-02")
		additions = append(additions, fmt.Sprintf("PARTITION %s VALUES LESS THAN (TO_DAYS('%s'))", name, next))
	}
	return additions, nil
}

// RunMaintainPartitions 持有 MySQL 会话级命名锁并为白名单月分区表预览或执行未来月分区扩展。
func RunMaintainPartitions(ctx context.Context, opts PartitionOptions) error {
	dsn := strings.TrimSpace(opts.DatabaseURL)
	if dsn == "" {
		return errors.New("缺少 DATABASE_URL")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	through, err := ParseThroughMonth(strings.TrimSpace(opts.Through), nowFn())
	if err != nil {
		return err
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}

	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	db, err := mysql.Connect(runCtx, dsn, opts.MySQLCAPath, mysql.PoolLimits{
		MaxConnections: 1,
		MaxLifetime:    5 * time.Minute,
		IdleTimeout:    time.Minute,
	}, mysql.IsolationRepeatableRead)
	if err != nil {
		return fmt.Errorf("连接 MySQL 失败: %w", err)
	}
	defer func() { _ = db.Close() }()

	conn, err := db.Conn(runCtx)
	if err != nil {
		return fmt.Errorf("获取分区维护连接失败: %w", err)
	}
	defer func() { _ = conn.Close() }()

	var locked int
	if err := conn.QueryRowContext(runCtx, "SELECT GET_LOCK('wattharbor_partition_maintenance', 0)").Scan(&locked); err != nil {
		return fmt.Errorf("获取分区维护锁失败: %w", err)
	}
	if locked != 1 {
		return errors.New("另一维护会话持有分区锁")
	}
	defer func() {
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer releaseCancel()
		var released sql.NullInt64
		_ = conn.QueryRowContext(releaseCtx, "SELECT RELEASE_LOCK('wattharbor_partition_maintenance')").Scan(&released)
	}()

	if _, err := conn.ExecContext(runCtx, "SET SESSION lock_wait_timeout = 10"); err != nil {
		return fmt.Errorf("设置锁等待超时失败: %w", err)
	}
	if _, err := conn.ExecContext(runCtx, "SET SESSION time_zone = '+00:00'"); err != nil {
		return fmt.Errorf("设置会话时区失败: %w", err)
	}

	planned := 0
	for _, table := range partitionTables {
		additions, err := maintainTablePartitions(runCtx, conn, table, through, opts.Apply, stdout)
		if err != nil {
			return err
		}
		planned += additions
	}
	_, _ = fmt.Fprintf(stdout, "合计 %d 个新月分区；未删除历史数据。\n", planned)
	return nil
}

func maintainTablePartitions(ctx context.Context, conn *sql.Conn, table string, through time.Time, apply bool, stdout io.Writer) (int, error) {
	parts, err := loadTablePartitions(ctx, conn, table)
	if err != nil {
		return 0, err
	}
	if len(parts) < 2 {
		return 0, fmt.Errorf("%s.%s: 缺少预期分区", targetSchema, table)
	}
	lastBoundary := parts[len(parts)-2].Description
	if _, err := strconv.ParseInt(lastBoundary, 10, 64); err != nil {
		return 0, fmt.Errorf("%s.%s: 无效分区边界 %q", targetSchema, table, lastBoundary)
	}
	var dateStr string
	if err := conn.QueryRowContext(ctx, "SELECT DATE_FORMAT(FROM_DAYS(?), '%Y-%m-%d')", lastBoundary).Scan(&dateStr); err != nil {
		return 0, fmt.Errorf("%s.%s: 解析分区边界日期失败: %w", targetSchema, table, err)
	}
	boundaryDate, err := time.Parse("2006-01-02", dateStr)
	if err != nil {
		return 0, fmt.Errorf("%s.%s: 分区边界日期无效: %w", targetSchema, table, err)
	}
	additions, err := PlanPartitionAdditions(parts, boundaryDate, through)
	if err != nil {
		return 0, fmt.Errorf("%s.%s: %w", targetSchema, table, err)
	}
	if len(additions) == 0 {
		return 0, nil
	}
	action := "预览"
	if apply {
		action = "执行"
	}
	_, _ = fmt.Fprintf(stdout, "%s.%s: %d 个月分区，%s\n", targetSchema, table, len(additions), action)
	if apply {
		alterSQL := fmt.Sprintf(
			"ALTER TABLE `%s`.`%s` REORGANIZE PARTITION p_max INTO (%s,PARTITION p_max VALUES LESS THAN MAXVALUE)",
			targetSchema, table, strings.Join(additions, ","),
		)
		if _, err := conn.ExecContext(ctx, alterSQL); err != nil {
			return 0, fmt.Errorf("%s.%s: 扩展分区失败: %w", targetSchema, table, err)
		}
	}
	return len(additions), nil
}

func loadTablePartitions(ctx context.Context, conn *sql.Conn, table string) ([]PartitionEntity, error) {
	rows, err := conn.QueryContext(
		ctx,
		`SELECT COALESCE(partition_name, ''), COALESCE(partition_description, ''), COALESCE(partition_expression, '')
		 FROM information_schema.partitions
		 WHERE table_schema = ? AND table_name = ?
		 ORDER BY partition_ordinal_position`,
		targetSchema, table,
	)
	if err != nil {
		return nil, fmt.Errorf("查询 %s.%s 分区信息失败: %w", targetSchema, table, err)
	}
	defer func() { _ = rows.Close() }()

	var parts []PartitionEntity
	for rows.Next() {
		var p PartitionEntity
		if err := rows.Scan(&p.Name, &p.Description, &p.Expression); err != nil {
			return nil, fmt.Errorf("读取 %s.%s 分区行失败: %w", targetSchema, table, err)
		}
		parts = append(parts, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历 %s.%s 分区失败: %w", targetSchema, table, err)
	}
	return parts, nil
}
