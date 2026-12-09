package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// createStationsPricingTables 创建站点与计费规则相关的 4 张表。
func createStationsPricingTables(ctx context.Context) error {
	if err := schema.Create(ctx, "station", func(table *schema.Blueprint) {
		stdTable(table, "充电站点")
		table.ID().Comment("记录主键 ID")
		table.String("name").Length(128).Comment("业务名称")
		table.String("address").Length(255).Nullable().Comment("站点地址")
		table.Decimal("longitude", 11, 8).Comment("经度，单位十进制度")
		table.Decimal("latitude", 10, 8).Comment("纬度，单位十进制度")
		table.String("contact_phone").Length(32).Nullable().Comment("联系电话")
		table.Enum("status", "active", "disabled", "construction").Default("active").Comment("当前业务状态；取值 active / disabled / construction")
		table.BigInteger("pricing_template_id").Unsigned().Nullable().Comment("计费模板 ID")
		table.JSON("config_json").Nullable().Comment("业务配置 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.Index("latitude", "longitude").Name("idx_geo")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "pricing_template", func(table *schema.Blueprint) {
		stdTable(table, "计费模板")
		table.ID().Comment("记录主键 ID")
		table.String("name").Length(64).Comment("模板名称")
		table.String("remark").Length(255).Default("").Comment("模板备注")
		table.JSON("spec_json").Comment("计费规则 JSON")
		table.JSON("display_json").Comment("用户端展示开关 JSON")
		table.Enum("status", "active", "disabled").Default("active").Comment("当前业务状态；取值 active / disabled")
		table.Integer("version").Unsigned().Default(1).Comment("业务版本号")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.Index("status").Name("idx_status")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "pricing_rule", func(table *schema.Blueprint) {
		stdTable(table, "计费规则")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("template_id").Unsigned().Nullable().Comment("计费模板 ID")
		table.String("name").Length(128).Comment("业务名称")
		table.JSON("name_i18n").Nullable().Comment("按语言保存的名称文案 JSON")
		table.BigInteger("station_id").Unsigned().Nullable().Comment("充电站点 ID")
		table.String("device_id").Length(64).Nullable().Comment("设备全局唯一编号")
		table.Integer("version").Unsigned().Default(1).Comment("业务版本号")
		table.Enum("status", "active", "disabled").Default("active").Comment("当前业务状态；取值 active / disabled")
		dt3(table, "effective_from").Nullable().Comment("计费规则生效时间")
		dt3(table, "effective_to").Nullable().Comment("计费规则失效时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.JSON("spec_json").Comment("完整计费规则 JSON")
		table.Enum("channel", "default", "temp", "card").Default("default").Comment("计费通道，选择费率倍数")
		table.Index("station_id", "status").Name("idx_station_status")
		table.Index("template_id", "station_id", "status").Name("idx_template_station")
		table.Index("device_id", "status").Name("idx_device")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "pricing_publication", func(table *schema.Blueprint) {
		collation0900Table(table, "计费规则发布版本和请求幂等摘要")
		table.Char("request_id").Length(36).Charset("ascii").Collation("ascii_bin").Comment("幂等请求 ID")
		table.BigInteger("actor_id").Unsigned().Comment("操作人 ID")
		table.Char("payload_hash").Length(64).Charset("ascii").Collation("ascii_general_ci").Comment("请求或事件载荷摘要，用于检验幂等重试内容一致性")
		table.BigInteger("rule_id").Unsigned().Comment("已发布计费规则 ID")
		table.Integer("version").Unsigned().Comment("业务版本号")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("request_id")
		table.Unique("rule_id").Name("uk_rule")
	}); err != nil {
		return err
	}

	return nil
}
