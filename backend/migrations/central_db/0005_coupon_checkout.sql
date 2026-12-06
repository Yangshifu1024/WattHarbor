-- +goose Up

-- 扫码下单预占优惠券。status 只在末尾追加 reserved，避免重排已有 ENUM 序号。
-- reserved：发放记录被未过期的待支付意图占用，尚未核销。
-- reserved_intent_id 为空表示未预占；唯一键保证一张券最多被一个意图占用。
ALTER TABLE `coupon_grant`
  MODIFY COLUMN `status` enum('unused','used','expired','reserved') COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'unused' COMMENT '当前业务状态；取值 unused / used / expired / reserved',
  ADD COLUMN `reserved_intent_id` char(36) CHARACTER SET ascii COLLATE ascii_bin DEFAULT NULL COMMENT '预占该券的支付意图 ID；未预占时为空' AFTER `used_at`,
  ADD UNIQUE KEY `uk_coupon_grant_reserved_intent` (`reserved_intent_id`);

-- 待支付意图上的生成列与端口预占同一思路：只有 initiated 且已选券时占住发放记录。
-- 多个 NULL 不冲突，已支付、已过期意图不再占用。
ALTER TABLE `charge_payment_intent`
  ADD COLUMN `active_coupon_grant_id` bigint unsigned GENERATED ALWAYS AS ((case when (`status` = _utf8mb4'initiated' and `coupon_grant_id` is not null) then `coupon_grant_id` else NULL end)) STORED COMMENT '待支付意图占用的优惠券发放记录 ID；空值表示未占用' AFTER `coupon_grant_id`,
  ADD UNIQUE KEY `uk_active_coupon_grant` (`active_coupon_grant_id`);

-- 一笔充电支付只保留一条核销。重放按 biz_type + biz_id 取回原折扣与订单号。
ALTER TABLE `coupon_redemption`
  ADD UNIQUE KEY `uk_coupon_redemption_biz` (`biz_type`, `biz_id`);

-- +goose Down

ALTER TABLE `coupon_redemption`
  DROP INDEX `uk_coupon_redemption_biz`;

ALTER TABLE `charge_payment_intent`
  DROP INDEX `uk_active_coupon_grant`,
  DROP COLUMN `active_coupon_grant_id`;

ALTER TABLE `coupon_grant`
  DROP INDEX `uk_coupon_grant_reserved_intent`,
  DROP COLUMN `reserved_intent_id`,
  MODIFY COLUMN `status` enum('unused','used','expired') COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'unused' COMMENT '当前业务状态；取值 unused / used / expired';
