package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// addDeviceConfigSchema 新增设备参数模板表与设备期望参数/实机快照/同步状态表。
func addDeviceConfigSchema(ctx context.Context) error {
	if err := schema.Create(ctx, "device_config_template", func(table *schema.Blueprint) {
		stdTable(table, "设备参数模板")
		table.ID().Comment("模板主键 ID")
		table.String("name").Length(64).Comment("模板名称")
		table.String("protocol_adapter").Length(32).Default("dc589").Comment("适配通信协议，如 dc589")
		table.String("description").Length(255).Nullable().Comment("模板用途说明")
		table.JSON("config_json").Comment("完整参数配置 JSON（含本地参数、移除检测功率与心跳周期）")
		table.BigInteger("created_by").Unsigned().Comment("创建管理员 ID")
		table.BigInteger("updated_by").Unsigned().Comment("最近更新管理员 ID")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.String("live_name").Length(64).StoredAs("IF(`deleted_at` IS NULL, `name`, NULL)").Comment("未删除模板名称，用于约束有效模板重名唯一")
		table.Unique("live_name").Name("uk_live_template_name")
		table.Unique("name", "deleted_at").Name("uk_template_name")
		table.Index("protocol_adapter", "deleted_at").Name("idx_protocol_deleted")
	}); err != nil {
		return err
	}

	return schema.Create(ctx, "device_config_state", func(table *schema.Blueprint) {
		stdTable(table, "设备期望参数配置、实机快照与同步状态")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.String("protocol_adapter").Length(32).Default("dc589").Comment("设备协议适配器标识")
		table.BigInteger("desired_version").Unsigned().Default(0).Comment("期望配置递增版本号，用于乐观锁与网关回写防乱序")
		table.JSON("desired_config_json").Nullable().Comment("管理员最新保存或套用的期望参数配置 JSON")
		table.BigInteger("source_template_id").Unsigned().Nullable().Comment("最近一次套用的来源模板 ID（仅用于追溯）")
		table.String("source_template_name").Length(64).Nullable().Comment("最近一次套用的来源模板名称快照")
		table.JSON("reported_local_json").Nullable().Comment("最近一次从实机读取或上报解析的本地参数快照 JSON")
		table.Integer("reported_remove_power_deciwatts").Unsigned().Nullable().Comment("最近一次实机 E1 上报的移除检测功率，单位 0.1 W")
		dt3(table, "reported_at").Nullable().Comment("实机配置快照最后刷新时间")
		table.Enum("sync_status", "unconfigured", "pending", "synced", "failed").Default("unconfigured").Comment("整体同步状态；取值 unconfigured / pending / synced / failed")
		table.Enum("local_sync_status", "unconfigured", "pending", "synced", "failed").Default("unconfigured").Comment("0xC3 本地参数子项同步状态；取值 unconfigured / pending / synced / failed")
		table.Enum("remove_power_sync_status", "unconfigured", "pending", "synced", "failed").Default("unconfigured").Comment("0xE0 移除检测功率子项同步状态；取值 unconfigured / pending / synced / failed")
		table.Enum("heartbeat_sync_status", "unconfigured", "pending", "synced", "failed").Default("unconfigured").Comment("0xA6 心跳周期期望下发状态；取值 unconfigured / pending / synced / failed")
		table.BigInteger("synced_version").Unsigned().Default(0).Comment("最近一次全部子项同步完成对应的期望版本号")
		table.TinyInteger("last_error_code").Unsigned().Nullable().Comment("最近一次设备拒绝或同步失败错误码")
		table.String("last_error_msg").Length(255).Nullable().Comment("最近一次同步失败的脱敏可读说明")
		dt3(table, "last_synced_at").Nullable().Comment("最近一次同步完成时间")
		table.BigInteger("updated_by").Unsigned().Nullable().Comment("最近修改期望配置的管理员 ID")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.Primary("device_id")
		table.Index("sync_status", "updated_at").Name("idx_sync_status")
	})
}
