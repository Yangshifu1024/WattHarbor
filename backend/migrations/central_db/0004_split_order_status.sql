-- +goose Up

-- 彻底分离充电订单的业务履约状态与支付资金状态：
-- 1. business_status 由只读生成列升级为真实可写列，仅随设备启停与业务流程更新，不受退款影响。
-- 2. 移除混装业务与退款语义的 status 列及其旧索引，重建 idx_user_ongoing 指向 business_status。
ALTER TABLE `charge_order`
  DROP INDEX `idx_user_ongoing`,
  DROP INDEX `idx_status`,
  DROP INDEX `idx_business_status`,
  DROP COLUMN `business_status`,
  ADD COLUMN `business_status` enum('pending_start','charging','completed','failed','cancelled') COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'pending_start' COMMENT '订单业务履约状态：待启动、充电中、已完成、启动失败、已取消；仅随设备启停与业务流程更新，不受退款影响' AFTER `payment_order_id`,
  ADD KEY `idx_user_ongoing` (`user_id`,`deleted_at`,`business_status`,`id`),
  ADD KEY `idx_business_status` (`business_status`),
  COMMENT='充电订单(独立业务状态与支付状态)';

UPDATE `charge_order`
SET `business_status` = CASE
  WHEN `status` IN ('pending_payment', 'paid') THEN 'pending_start'
  WHEN `status` = 'charging' THEN 'charging'
  WHEN `status` = 'cancelled' THEN 'cancelled'
  WHEN `status` = 'failed' THEN 'failed'
  WHEN `status` IN ('refunding', 'refunded') AND `started_at` IS NULL THEN 'failed'
  ELSE 'completed'
END;

ALTER TABLE `charge_order`
  DROP COLUMN `status`;

-- +goose Down

ALTER TABLE `charge_order`
  DROP INDEX `idx_user_ongoing`,
  DROP INDEX `idx_business_status`,
  ADD COLUMN `status` enum('pending_payment','paid','charging','completed','cancelled','failed','refunding','refunded') COLLATE utf8mb4_unicode_ci NOT NULL DEFAULT 'pending_payment' COMMENT '订单内部状态，用于启动、结束和退款处理：待支付、已支付、充电中、完成、取消、失败、退款中、已退款' AFTER `payment_order_id`;

UPDATE `charge_order`
SET `status` = CASE
  WHEN `business_status` = 'pending_start' THEN IF(`payment_status` = 'paid', 'paid', 'pending_payment')
  WHEN `business_status` = 'charging' THEN 'charging'
  WHEN `business_status` = 'cancelled' THEN 'cancelled'
  WHEN `business_status` = 'failed' THEN IF(`payment_status` = 'refunded', 'refunded', 'failed')
  WHEN `payment_status` = 'refunded' THEN 'refunded'
  ELSE 'completed'
END;

ALTER TABLE `charge_order`
  DROP COLUMN `business_status`,
  ADD COLUMN `business_status` enum('pending_start','charging','completed') COLLATE utf8mb4_unicode_ci GENERATED ALWAYS AS ((case when (`status` in (_utf8mb4'pending_payment',_utf8mb4'paid')) then _utf8mb4'pending_start' when (`status` = _utf8mb4'charging') then _utf8mb4'charging' else _utf8mb4'completed' end)) STORED COMMENT '展示状态，由 status 自动生成：待支付或已支付为 pending_start，充电中为 charging，其余为 completed' AFTER `status`,
  ADD KEY `idx_user_ongoing` (`user_id`,`deleted_at`,`status`,`id`),
  ADD KEY `idx_status` (`status`),
  ADD KEY `idx_business_status` (`business_status`),
  COMMENT='充电订单(内部生命周期及独立业务、支付状态)';
