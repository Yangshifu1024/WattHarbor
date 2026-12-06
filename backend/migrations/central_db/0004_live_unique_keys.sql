-- +goose Up

-- uk_phone 覆盖全部行，软删后的手机号无法再次绑定。
-- live_phone 只保留未删除行的号码。MySQL 唯一索引把 NULL 视为互不相同，未绑定和已软删都不互斥。
-- 已发布的 uk_phone 比新约束更严，正常数据不会重复。若该唯一键已被去掉且有效号码重复，
-- 保留 id 较小的一条，其余清空号码，避免新建唯一键失败。这条更新匹配不到行时不改写号码。
-- 清理若已提交而随后的 DDL 失败，可按同一条件重放，不会再次清空唯一号码。
UPDATE `user` AS later
INNER JOIN `user` AS earlier
  ON earlier.phone = later.phone
 AND earlier.phone IS NOT NULL
 AND earlier.deleted_at IS NULL
 AND later.deleted_at IS NULL
 AND earlier.id < later.id
SET later.phone = NULL
WHERE later.phone IS NOT NULL
  AND later.deleted_at IS NULL;

-- idx_phone 保留按号码等值查找。唯一性只由 uk_live_phone 承担，不再覆盖已软删行。
ALTER TABLE `user`
  ADD COLUMN `live_phone` varchar(11) COLLATE utf8mb4_unicode_ci
    GENERATED ALWAYS AS (IF(`deleted_at` IS NULL, `phone`, NULL)) STORED
    COMMENT '未删除且已绑定的手机号；未绑定或已软删为 NULL，用于约束有效号码唯一',
  ADD UNIQUE KEY `uk_live_phone` (`live_phone`),
  ADD KEY `idx_phone` (`phone`),
  DROP INDEX `uk_phone`;

-- +goose Down

-- 若软删后已重新绑定同一手机号，须先消除重复，再恢复覆盖全部行的 uk_phone。
ALTER TABLE `user`
  DROP INDEX `uk_live_phone`,
  DROP INDEX `idx_phone`,
  DROP COLUMN `live_phone`,
  ADD UNIQUE KEY `uk_phone` (`phone`);
