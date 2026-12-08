-- +goose Up

-- role_assignments：shipfastlabs/grant 角色分配表。
-- 仅用于同步及查询管理员账号与内置枚举角色（role.code）的绑定关系；管理员主键来自 admin_user(id)。
CREATE TABLE `role_assignments` (
  `id` bigint unsigned NOT NULL AUTO_INCREMENT COMMENT '记录主键 ID',
  `user_id` bigint unsigned NOT NULL COMMENT '管理员账号 ID，引用 admin_user.id',
  `role` varchar(255) COLLATE utf8mb4_unicode_ci NOT NULL COMMENT '角色编码，对齐 backend-go/roles 定义的内置 Role 枚举值',
  `scopeable_type` varchar(255) COLLATE utf8mb4_unicode_ci DEFAULT NULL COMMENT '可选作用范围实体类型',
  `scopeable_id` bigint unsigned DEFAULT NULL COMMENT '可选作用范围实体 ID',
  `created_at` datetime(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT '记录创建时间',
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_grant_assignment` (`user_id`,`role`,`scopeable_type`,`scopeable_id`),
  KEY `idx_grant_scope` (`scopeable_type`,`scopeable_id`),
  CONSTRAINT `fk_grant_admin_user` FOREIGN KEY (`user_id`) REFERENCES `admin_user` (`id`) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='shipfastlabs/grant 管理员角色分配关系';

INSERT IGNORE INTO `role_assignments` (`user_id`, `role`)
SELECT a.`id`, r.`code`
FROM `admin_user` a
JOIN `role` r ON r.`id` = a.`role_id`
WHERE a.`deleted_at` IS NULL AND r.`deleted_at` IS NULL;

-- +goose Down

DROP TABLE IF EXISTS `role_assignments`;
