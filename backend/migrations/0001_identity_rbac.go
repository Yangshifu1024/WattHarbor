package migrations

import (
	"context"

	"go.laravel.com/db"
	"go.laravel.com/schema"
)

// createIdentityRBACTables 创建账号、认证与 RBAC 权限相关的 8 张表。
func createIdentityRBACTables(ctx context.Context) error {
	if err := schema.Create(ctx, "snowflake_state", func(table *schema.Blueprint) {
		stdTable(table, "Snowflake 编号分配状态，业务事务内行锁串行分配")
		table.TinyInteger("id").Unsigned().Comment("分配器标识；当前仅共享节点 0，固定为 1")
		table.BigInteger("last_millisecond").Unsigned().Default(0).Comment("相对 2020-01-01 UTC 的最后逻辑毫秒；防止回拨或重启重复分配")
		table.SmallInteger("sequence").Unsigned().Default(0).Comment("同一逻辑毫秒内的 12 位序列，取值 0–4095")
		table.Primary("id")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "user", func(table *schema.Blueprint) {
		stdTable(table, "终端用户")
		table.ID().Comment("Snowflake 用户 ID，由业务显式分配；兼容历史自增 ID")
		table.Binary("openid").Length(64).Comment("微信 openid")
		table.Binary("unionid").Length(64).Nullable().Comment("微信开放平台用户统一标识")
		table.String("nickname").Length(64).Nullable().Comment("用户昵称")
		table.String("avatar_url").Length(512).Nullable().Comment("用户头像 URL")
		table.String("phone").Length(11).Nullable().Comment("明文中国大陆手机号；未绑定为 NULL")
		table.Enum("gender", "unknown", "male", "female").Default("unknown").Comment("用户性别；unknown 未知、male 男、female 女")
		table.Enum("status", "active", "frozen").Default("active").Comment("当前业务状态；取值 active / frozen")
		dt3(table, "first_seen_at").UseCurrent().Comment("首次识别用户时间")
		dt3(table, "last_login_at").Nullable().Comment("最近登录时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.BigInteger("inviter_id").Unsigned().Nullable().Comment("介绍人 user.id，绑定后不可自行更改")
		table.Binary("live_openid").Length(64).StoredAs("IF(`deleted_at` IS NULL, `openid`, NULL)").Comment("未删除记录的业务身份，用于约束有效记录唯一")
		table.Unique("live_openid").Name("uk_live_openid")
		table.Unique("openid", "deleted_at").Name("uk_openid")
		table.Unique("phone").Name("uk_phone")
		table.Index("status").Name("idx_status")
		table.Index("inviter_id").Name("idx_user_inviter")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "user_login_identity", func(table *schema.Blueprint) {
		collation0900Table(table, "用户登录身份关联")
		table.Binary("openid").Length(64).Comment("微信用户在当前应用下的唯一标识")
		table.Primary("openid")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "role", func(table *schema.Blueprint) {
		stdTable(table, "角色")
		table.ID().Comment("记录主键 ID")
		table.String("code").Length(64).Comment("业务唯一编码")
		table.String("name").Length(128).Comment("业务名称")
		table.String("description").Length(255).Nullable().Comment("业务说明")
		table.Boolean("is_builtin").Default(false).Comment("内置不可删")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.String("active_code").Length(64).StoredAs("if((`deleted_at` is null),`code`,NULL)").Comment("未删除角色的编码，用于约束有效角色编码唯一")
		table.Unique("code", "deleted_at").Name("uk_code")
		table.Unique("active_code").Name("uk_active_code")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "admin_user", func(table *schema.Blueprint) {
		stdTable(table, "管理员账号")
		table.ID().Comment("记录主键 ID")
		table.String("username").Length(64).Comment("管理员登录用户名")
		table.String("display_name").Length(128).Nullable().Comment("管理员显示名称")
		table.String("password_hash").Length(255).Comment("管理员密码的单向哈希值")
		table.String("phone").Length(32).Nullable().Comment("管理员联系电话")
		table.String("email").Length(128).Nullable().Comment("联系邮箱")
		table.BigInteger("role_id").Unsigned().Nullable().Comment("管理员角色 ID")
		table.String("mfa_secret").Length(64).Nullable().Comment("TOTP 密钥(base32，启用前为待确认状态)")
		table.Boolean("mfa_enabled").Default(false).Comment("是否启用多因素认证，0 否、1 是")
		table.BigInteger("mfa_secret_version").Unsigned().Default(0).Comment("TOTP 密钥代际，仅换密钥或清除时递增，独立于 auth_version")
		table.BigInteger("mfa_last_step").Nullable().Comment("当前密钥最后消费的30秒时间步，NULL 表示未消费，拒绝小于等于此值的验证码")
		table.Enum("status", "active", "disabled", "locked").Default("active").Comment("当前业务状态；取值 active / disabled / locked")
		dt3(table, "last_login_at").Nullable().Comment("最近登录时间")
		table.Integer("failed_login_count").Unsigned().Default(0).Comment("连续登录失败次数")
		dt3(table, "locked_until").Nullable().Comment("登录锁定到期时间")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		dt3(table, "updated_at").UseCurrent().UseCurrentOnUpdate().Comment("记录更新时间")
		dt3(table, "deleted_at").Nullable().Comment("软删除时间")
		table.BigInteger("deleted_by").Unsigned().Nullable().Comment("删除人 ID")
		table.String("active_username").Length(64).StoredAs("if((`deleted_at` is null),`username`,NULL)").Comment("未删除管理员的用户名，用于约束有效用户名唯一")
		table.BigInteger("auth_version").Unsigned().Default(0).Comment("认证版本号，递增后旧登录凭证失效")
		table.Unique("username", "deleted_at").Name("uk_username")
		table.Unique("active_username").Name("uk_active_username")
		table.Index("mfa_enabled", "mfa_secret").Name("idx_mfa_state")
	}); err != nil {
		return err
	}
	if _, err := db.Exec(ctx, "ALTER TABLE `admin_user` ADD INDEX `idx_role_deleted` (`role_id`,`deleted_at`) COMMENT '按角色当前锁读未删除账号引用，避免扫描无关角色账号'"); err != nil {
		return err
	}

	if err := schema.Create(ctx, "role_assignments", func(table *schema.Blueprint) {
		stdTable(table, "shipfastlabs/grant 管理员角色分配关系")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("user_id").Unsigned().Comment("管理员账号 ID，引用 admin_user.id")
		table.String("role").Length(255).Comment("角色编码，对齐 backend/roles 定义的内置 Role 枚举值")
		table.String("scopeable_type").Length(255).Nullable().Comment("可选作用范围实体类型")
		table.BigInteger("scopeable_id").Unsigned().Nullable().Comment("可选作用范围实体 ID")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("user_id", "role", "scopeable_type", "scopeable_id").Name("uk_grant_assignment")
		table.Index("scopeable_type", "scopeable_id").Name("idx_grant_scope")
		table.Foreign("user_id").References("admin_user", "id").CascadeOnDelete().Name("fk_grant_admin_user")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "admin_data_scope", func(table *schema.Blueprint) {
		stdTable(table, "后台账号数据范围")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("admin_user_id").Unsigned().Comment("管理员 ID")
		table.Enum("scope_type", "station", "vendor").Comment("后台数据权限范围类型；取值 station / vendor")
		table.BigInteger("scope_id").Unsigned().Comment("数据权限范围对象 ID")
		table.BigInteger("created_by").Unsigned().Comment("创建人 ID")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("admin_user_id", "scope_type", "scope_id").Name("uk_user_scope")
		table.Index("admin_user_id").Name("idx_user")
	}); err != nil {
		return err
	}

	if err := schema.Create(ctx, "admin_field_mask", func(table *schema.Blueprint) {
		stdTable(table, "角色字段脱敏规则")
		table.ID().Comment("记录主键 ID")
		table.BigInteger("role_id").Unsigned().Comment("管理员角色 ID")
		table.String("resource").Length(64).Comment("目标业务资源标识")
		table.String("field").Length(64).Comment("需要脱敏的字段名")
		dt3(table, "created_at").UseCurrent().Comment("记录创建时间")
		table.Unique("role_id", "resource", "field").Name("uk_role_resource_field")
	}); err != nil {
		return err
	}

	return nil
}
