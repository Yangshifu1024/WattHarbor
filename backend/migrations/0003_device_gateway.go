package migrations

import (
	"context"

	"go.laravel.com/schema"
)

// createDeviceGatewayTables 创建设备、端口、网关指令与投递相关的 16 张表。
func createDeviceGatewayTables(ctx context.Context) error {
	if err := schema.Create(ctx, "vendor", func(table *schema.Blueprint) {
		stdTable(table, "硬件厂适配器注册表")
		table.ID().Comment("记录主键 ID")
		table.String("vendor_code").Length(64).Comment("唯一编码,如 vendor_a")
		table.String("vendor_name").Length(128).Comment("厂商名")
		table.String("adapter_class").Length(256).Comment("Go 注册的协议适配器标识，如 dc589")
		table.Enum("protocol", "tcp", "mqtt", "hybrid").Default("tcp").Comment("设备协议标识；取值 tcp / mqtt / hybrid")
		table.JSON("config_json").Nullable().Comment("厂商私有配置(JSON,字段在适配器内解析)")
		table.Enum("status", "enabled", "disabled").Default("enabled").Comment("当前业务状态；取值 enabled / disabled")
		dt3(table, "enabled_at").Nullable().Comment("启用时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.String("live_vendor_code").Length(64).StoredAs("case when (`deleted_at` is null) then `vendor_code` else NULL end").Comment("未删除厂商的业务编码，用于约束有效厂商编码唯一")
		table.Unique("vendor_code", "deleted_at").Name("uk_vendor_code")
		table.Unique("live_vendor_code").Name("uk_vendor_live_code")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device", func(table *schema.Blueprint) {
		stdTable(table, "设备元数据")
		table.ID().Comment("记录主键 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号，由对应厂商协议解释")
		table.BigInteger("vendor_id").Unsigned().Comment("设备厂商 ID")
		table.BigInteger("station_id").Unsigned().Nullable().Comment("所属站点(冗余自站点表)")
		table.TinyInteger("port_count").Unsigned().Default(2).Comment("端口数")
		table.String("model").Length(128).Nullable().Comment("设备型号")
		table.String("firmware_version").Length(64).Nullable().Comment("设备当前固件版本")
		table.String("mac_addr").Length(32).Nullable().Comment("设备 MAC 地址")
		table.Enum("status", "enabled", "disabled", "retired").Default("enabled").Comment("当前业务状态；取值 enabled / disabled / retired")
		dt3(table, "last_seen_at").Nullable().Comment("设备最近在线时间")
		dt3(table, "last_heartbeat_at").Nullable().Comment("最近心跳时间")
		table.TinyInteger("signal_strength").Unsigned().Nullable().Comment("最近心跳上报的信号强度原始值，NULL 表示尚未上报")
		dt3(table, "signal_at").Nullable().Comment("最近信号强度心跳的 UTC 接收时间，只按事件时间前进")
		table.String("last_ip").Length(45).Nullable().Comment("设备最近连接的 IP 地址")
		dt3(table, "registered_at").Nullable().Comment("设备首次注册时间")
		table.JSON("config_json").Nullable().Comment("业务配置 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.String("live_device_id").Length(64).StoredAs("IF(`deleted_at` IS NULL, `device_id`, NULL)").Comment("未删除记录的业务编码，用于约束有效记录唯一")
		table.Unique("live_device_id").Name("uk_live_device_id")
		table.Unique("device_id", "deleted_at").Name("uk_device_id")
		table.Index("vendor_id").Name("idx_vendor")
		table.Index("station_id").Name("idx_station")
		table.Index("status").Name("idx_status")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device_port", func(table *schema.Blueprint) {
		stdTable(table, "设备端口(每端口独立二维码)")
		table.ID().Comment("记录主键 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.TinyInteger("port_no").Unsigned().Comment("设备充电端口号，从 1 开始")
		table.String("port_code").Length(64).Comment("端口二维码字符串")
		table.Enum("status", "idle", "charging", "full", "fault", "disabled").Default("idle").Comment("当前业务状态；取值 idle / charging / full / fault / disabled")
		table.String("current_order_id").Length(64).Nullable().Comment("正在充电订单 ID(冗余自 charge_order)")
		table.TinyInteger("reported_status").Unsigned().Nullable().Comment("最近心跳上报的端口状态码，与业务预约状态独立")
		dt3(table, "reported_status_at").Nullable().Comment("最近端口状态心跳的 UTC 接收时间，只按事件时间前进")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.String("live_port_code").Length(64).StoredAs("IF(`deleted_at` IS NULL, `port_code`, NULL)").Comment("未删除记录的业务编码，用于约束有效记录唯一")
		table.Unique("live_port_code").Name("uk_live_port_code")
		table.Unique("device_id", "port_no").Name("uk_device_port")
		table.Unique("port_code", "deleted_at").Name("uk_port_code")
		table.Index("device_id", "port_no").Name("idx_device")
		table.Index("status").Name("idx_status")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device_provision", func(table *schema.Blueprint) {
		stdTable(table, "设备开通请求幂等记录")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.JSON("request_json").Comment("业务请求参数快照 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("device_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device_session", func(table *schema.Blueprint) {
		stdTable(table, "设备长连接会话")
		table.ID().Comment("记录主键 ID")
		table.String("session_id").Length(64).Comment("会话 ID(UUID)")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.Enum("protocol", "tcp", "mqtt").Comment("设备协议标识；取值 tcp / mqtt")
		table.String("remote_addr").Length(64).Nullable().Comment("设备连接的远端地址与端口")
		dt3(table, "started_at").Comment("业务启动时间")
		dt3(table, "last_active_at").Comment("连接最近活动时间")
		dt3(table, "ended_at").Nullable().Comment("业务结束时间")
		table.String("close_reason").Length(64).Nullable().Comment("设备长连接结束原因")
		table.BigInteger("bytes_in").Unsigned().Nullable().Default(0).Comment("会话累计接收字节数")
		table.BigInteger("bytes_out").Unsigned().Nullable().Default(0).Comment("会话累计发送字节数")
		table.BigInteger("frames_in").Unsigned().Nullable().Default(0).Comment("会话累计接收协议帧数")
		table.BigInteger("frames_out").Unsigned().Nullable().Default(0).Comment("会话累计发送协议帧数")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("session_id").Name("uk_session")
		table.Index("device_id").Name("idx_device")
		table.Index("ended_at").Name("idx_ended_at")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device_event", func(table *schema.Blueprint) {
		stdTable(table, "设备事件及原始上下文")
		table.ID().Comment("记录主键 ID")
		table.Char("event_key").Length(64).Charset("ascii").Collation("ascii_bin").Comment("设备事件持久化幂等键")
		table.String("protocol_name").Length(32).Comment("产生事件的协议名称")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.String("event_type").Length(32).Comment("事件类型")
		table.TinyInteger("port_no").Unsigned().Default(0).Comment("设备事件的端口号，0 表示无端口、255 表示设备级故障")
		table.JSON("event_json").Comment("原始设备协议事件上下文 JSON")
		dt3(table, "received_at").Comment("报告接收时间")
		dt3(table, "processed_at").Nullable().Comment("设备事件成功同步到业务服务的时间，NULL 表示尚未完成")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("event_key").Name("uk_event_key")
		table.Index("processed_at", "id").Name("idx_unprocessed")
		table.Index("event_type", "processed_at", "id").Name("idx_pending_type")
		table.Index("device_id", "received_at").Name("idx_device_time")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device_meta", func(table *schema.Blueprint) {
		stdTable(table, "设备元数据")
		table.ID().Comment("记录主键 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.BigInteger("station_id").Unsigned().Nullable().Comment("充电站点 ID")
		table.BigInteger("vendor_id").Unsigned().Nullable().Comment("设备厂商 ID")
		table.String("model").Length(128).Nullable().Comment("设备型号")
		table.String("protocol_adapter").Length(32).Default("").Comment("创建设备时选定的通信协议")
		table.String("charge_mode").Length(32).Default("device_duration").Comment("设备计费方式标识，如 device_duration、device_energy、server_realtime_power")
		table.String("serial_no").Length(128).Nullable().Comment("设备出厂序列号")
		dt3(table, "warranty_until").Nullable().Comment("设备保修截止日期")
		table.Enum("status", "enabled", "disabled", "retired", "fault").Default("enabled").Comment("当前业务状态；取值 enabled / disabled / retired / fault")
		table.JSON("tags_json").Nullable().Comment("设备标签列表 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.String("live_device_id").Length(64).StoredAs("IF(`deleted_at` IS NULL, `device_id`, NULL)").Comment("未删除记录的业务身份，用于约束有效记录唯一")
		table.Unique("live_device_id").Name("uk_live_device_id")
		table.Unique("device_id", "deleted_at").Name("uk_device_id")
		table.Index("station_id").Name("idx_station")
		table.Index("status").Name("idx_status")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device_import", func(table *schema.Blueprint) {
		stdTable(table, "设备导入请求及执行重试状态")
		table.String("import_id").Length(36).Comment("设备导入请求 ID")
		table.BigInteger("actor_id").Unsigned().Comment("操作人 ID")
		table.JSON("request_json").Comment("业务请求参数快照 JSON")
		table.Enum("status", "pending", "completed", "failed").Default("pending").Comment("当前业务状态；取值 pending / completed / failed")
		table.String("last_error").Length(1024).Nullable().Comment("最近一次执行错误信息")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.Integer("attempts").Unsigned().Default(0).Comment("已尝试执行次数")
		table.Boolean("retryable").Default(true).Comment("当前失败是否允许自动重试，0 否、1 是")
		dt3(table, "next_attempt_at").UseCurrent().Comment("下次执行尝试时间")
		table.Primary("import_id")
		table.Index("retryable", "next_attempt_at").Name("idx_retry")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "device_import_identity", func(table *schema.Blueprint) {
		stdTable(table, "设备导入时的请求身份和参数校验快照")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.JSON("request_json").Comment("业务请求参数快照 JSON")
		table.Primary("device_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_command", func(table *schema.Blueprint) {
		stdTable(table, "设备启动命令和确认状态")
		table.String("command_id").Length(36).Charset("utf8mb4").Collation("utf8mb4_bin").Comment("设备指令 ID")
		table.String("stop_command_id").Length(36).Charset("utf8mb4").Collation("utf8mb4_bin").Comment("设备停止命令 ID")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.BigInteger("payment_order_id").Unsigned().Comment("支付订单 ID")
		table.String("order_no").Length(64).Comment("业务订单编号")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.TinyInteger("port_no").Unsigned().Comment("设备充电端口号，从 1 开始")
		table.String("port_code").Length(64).Comment("充电端口二维码唯一编码")
		table.BigInteger("port_id").Unsigned().Nullable().Comment("充电端口 ID")
		table.Boolean("owns_port").Default(false).Comment("是否由本条启动命令占用端口，0 否、1 是")
		table.Enum("status", "pending", "sent", "acked", "stopping", "rejected").Default("pending").Comment("当前业务状态；取值 pending / sent / acked / stopping / rejected")
		table.String("session_id").Length(36).Nullable().Comment("设备协议会话标识")
		table.String("stop_session_id").Length(36).Nullable().Comment("设备停止命令的协议会话标识")
		dt3(table, "sent_at").Nullable().Comment("设备指令发送时间")
		dt3(table, "stop_sent_at").Nullable().Comment("设备停止指令发送时间")
		table.String("error").Length(255).Nullable().Comment("设备指令执行错误说明")
		table.Boolean("result_reported").Default(false).Comment("是否已向订单服务同步设备执行结果，0 否、1 是")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		table.TinyInteger("charge_mode").Unsigned().Default(4).Comment("设备协议充电模式码，由协议适配器解释")
		table.SmallInteger("quantity").Unsigned().Default(1).Comment("设备启动指令数量，单位随充电模式和协议")
		table.TinyInteger("result_code").Unsigned().Nullable().Comment("设备启动应答结果码，0 表示成功")
		dt3(table, "ack_at").Nullable().Comment("设备启动确认时间")
		table.TinyInteger("consumer_type").Unsigned().Default(2).Comment("设备协议中的充电消费方式码")
		table.Integer("card_number").Unsigned().Default(0).Comment("设备协议中的在线卡卡号")
		table.SmallInteger("card_balance_units").Unsigned().Default(0).Comment("设备在线卡余额，单位为 0.1 元")
		table.Primary("command_id")
		table.Unique("stop_command_id").Name("uk_stop")
		table.Unique("charge_order_id").Name("uk_charge")
		table.Unique("order_no").Name("uk_order")
		table.Index("result_reported", "created_at").Name("idx_unreported")
		table.Index("device_id", "port_no", "session_id").Name("idx_ack_session")
		table.Index("device_id", "port_no", "stop_session_id").Name("idx_stop_ack_session")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_stop_command", func(table *schema.Blueprint) {
		stdTable(table, "设备停止命令和确认状态")
		table.String("command_id").Length(36).Comment("设备指令 ID")
		table.String("start_command_id").Length(36).Comment("设备启动命令 ID")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.String("order_no").Length(64).Comment("业务订单编号")
		table.BigInteger("user_id").Unsigned().Comment("充电用户 ID")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.TinyInteger("port_no").Unsigned().Comment("设备充电端口号，从 1 开始")
		table.BigInteger("port_id").Unsigned().Comment("充电端口 ID")
		table.Enum("status", "pending", "sent", "acked", "rejected").Default("pending").Comment("当前业务状态；取值 pending / sent / acked / rejected")
		table.String("session_id").Length(36).Nullable().Comment("设备协议会话标识")
		dt3(table, "sent_at").Nullable().Comment("设备指令发送时间")
		table.JSON("meter_json").Nullable().Comment("设备最终计量和停止原因 JSON")
		table.Boolean("result_reported").Default(false).Comment("是否已向订单服务同步设备执行结果，0 否、1 是")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.TinyInteger("result_code").Unsigned().Nullable().Comment("设备返回的停止应答码")
		dt3(table, "rejected_at").Nullable().Comment("设备停止请求被拒绝时间")
		table.Primary("command_id")
		table.Unique("charge_order_id").Name("uk_order")
		table.Index("result_reported", "charge_order_id").Name("idx_unreported")
		table.Index("status", "rejected_at").Name("idx_rejected")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_process", func(table *schema.Blueprint) {
		stdTable(table, "已确认充电订单的 A4 心跳过程记录，无自动保留期清理")
		table.ID().Comment("充电过程采样主键 ID")
		table.Char("event_key").Length(64).Charset("ascii").Collation("ascii_bin").Comment("来源设备心跳事件幂等键")
		table.BigInteger("charge_order_id").Unsigned().Comment("业务充电订单 ID，来自已确认启动命令")
		table.String("order_no").Length(64).Comment("业务充电订单编号，来自端口当前订单及启动命令")
		table.String("device_id").Length(64).Comment("设备全局唯一编号")
		table.TinyInteger("port_no").Unsigned().Comment("设备充电端口号，从 1 开始")
		dt3(table, "ts").Comment("平台接收本次心跳的 UTC 时间")
		table.Integer("power_deciwatts").Unsigned().Comment("设备上报当前功率，单位 0.1 瓦")
		table.Integer("charged_seconds").Unsigned().Comment("设备上报已充电时长，单位秒")
		table.Integer("remaining_seconds").Unsigned().Comment("设备上报剩余充电时长，单位秒")
		table.Integer("charged_mwh").Unsigned().Comment("设备上报已充电量，单位毫瓦时，协议精度为瓦时")
		table.Integer("remaining_mwh").Unsigned().Comment("设备上报剩余电量，单位毫瓦时，协议精度为瓦时")
		table.TinyInteger("signal_strength").Unsigned().Comment("设备上报信号强度原始值，0 为有效读数")
		table.TinyInteger("port_status").Unsigned().Nullable().Comment("同次心跳中的端口状态码，NULL 表示未上报")
		table.SmallInteger("voltage_v").Unsigned().Nullable().Comment("同次心跳中的整机电压，单位伏，NULL 表示未上报")
		table.SmallInteger("temperature_c").Nullable().Comment("同次心跳中的整机温度，单位摄氏度，NULL 表示未上报")
		table.TinyInteger("device_status").Unsigned().Nullable().Comment("同次心跳中的整机状态码，NULL 表示未上报")
		dt3(table, "created_at").UseCurrent().Comment("充电过程记录创建时间")
		table.Unique("event_key", "port_no").Name("uk_event_port")
		table.Index("order_no", "ts", "id").Name("idx_order_time")
		table.Index("order_no", "id").Name("idx_order_id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "charge_end_delivery", func(table *schema.Blueprint) {
		collation0900Table(table, "设备结束事件投递与重试")
		table.BigInteger("device_event_id").Unsigned().Comment("设备事件 ID")
		table.BigInteger("charge_order_id").Unsigned().Comment("充电订单 ID")
		table.JSON("payload_json").Comment("任务执行或投递载荷 JSON")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Primary("device_event_id")
		table.Index("charge_order_id").Name("idx_order")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "card_event_delivery", func(table *schema.Blueprint) {
		collation0900Table(table, "原生刷卡事件投递与重试")
		table.Char("event_key").Length(64).Charset("ascii").Collation("ascii_bin").Comment("设备事件持久化幂等键")
		table.JSON("response_json").Nullable().Comment("业务处理响应快照 JSON")
		table.Enum("status", "pending", "done").Default("pending").Comment("当前业务状态；取值 pending / done")
		table.Integer("attempts").Unsigned().Default(0).Comment("已尝试执行次数")
		dt3(table, "next_attempt_at").UseCurrent().Comment("下次执行尝试时间")
		table.String("last_error").Length(255).Nullable().Comment("最近一次执行错误信息")
		table.Primary("event_key")
		table.Index("status", "next_attempt_at").Name("idx_due")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "sync_delivery_retry", func(table *schema.Blueprint) {
		stdTable(table, "设备业务同步投递退避与核实记录，不覆盖业务状态")
		table.Enum("kind", "start", "end").Comment("投递类型：start 启动回执、end 结束事件")
		table.String("delivery_key").Length(64).Charset("ascii").Collation("ascii_bin").Comment("启动命令 UUID 或结束事件十进制 ID，投递身份幂等键")
		table.Enum("state", "retry", "review").Default("retry").Comment("retry 暂时失败、review 需人工核实；均按下次时刻重查，不代表业务已处理")
		table.Integer("attempts").Unsigned().Default(0).Comment("累计失败次数，跨 worker 重启保留")
		dt3(table, "next_attempt_at").UseCurrent().Comment("UTC 下次核实或投递时刻，普通失败指数退避至30分钟，核实项1小时重查")
		table.Enum("last_reason", "invalid", "unknown", "dependency", "retry").Nullable().Comment("固定脱敏分类：无效记录、未知结果、缺依赖、投递重试")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("最近元数据变更时间")
		table.Primary("kind", "delivery_key")
		table.Index("next_attempt_at", "kind").Name("idx_retry_due")
		table.Index("updated_at", "kind", "delivery_key").Name("idx_updated")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "gateway_event_outbox", func(table *schema.Blueprint) {
		stdTable(table, "与业务事务一起写入的待投递事件")
		table.ID().Comment("记录主键 ID")
		table.String("event_id").Length(64).Comment("事件唯一标识，用于追踪和幂等处理")
		table.String("stream").Length(64).Comment("Redis Stream 名称")
		table.JSON("envelope_json").Comment("待发布事件的统一信封 JSON")
		table.Enum("status", "pending", "published", "failed").Default("pending").Comment("当前业务状态；取值 pending / published / failed")
		table.Integer("retry_count").Unsigned().Default(0).Comment("已执行重试次数")
		table.String("last_error").Length(255).Nullable().Comment("最近一次执行错误信息")
		dt3(table, "scheduled_at").UseCurrent().Comment("计划执行时间")
		dt3(table, "published_at").Nullable().Comment("事件发布完成时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("event_id").Name("uk_event")
		table.Index("status", "scheduled_at").Name("idx_status_sched")
	}); err != nil {
		return err
	}

	return nil
}
