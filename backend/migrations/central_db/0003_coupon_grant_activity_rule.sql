-- +goose Up

-- 活动规则的发放上限按规则计。既有发放没有规则身份，保持 NULL，不回填。
-- 人工发放不写该列。统计时 NULL 的活动发放仍计入同模板，避免把迁移前已发数量忽略掉。
ALTER TABLE `coupon_grant`
  ADD COLUMN `activity_rule_id` bigint unsigned DEFAULT NULL COMMENT '发放所属的优惠券活动规则 ID，人工发放和迁移前的活动发放为空' AFTER `grant_source`,
  ADD KEY `idx_coupon_grant_activity_rule` (`activity_rule_id`, `user_id`);

-- +goose Down

ALTER TABLE `coupon_grant`
  DROP INDEX `idx_coupon_grant_activity_rule`,
  DROP COLUMN `activity_rule_id`;
