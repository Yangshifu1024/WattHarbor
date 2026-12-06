-- +goose Up

-- uk_device_port 覆盖全部行，软删后同一设备的端口号无法重建。
-- live_device_id 与 live_port_no 只保留未删除行。两者同时为 NULL 时，唯一索引不把已软删行互相排斥。
-- 已发布的 uk_device_port 比新约束更严，正常数据不会重复。若该唯一键已被去掉且有效端口重复，
-- 保留 id 较小的一条，其余写入软删时间，避免新建唯一键失败。匹配不到行时不改写端口。
-- 清理若已提交而随后的 DDL 失败，可按同一条件重放。idx_device 仍可供 (device_id, port_no) 查找。
UPDATE `device_port` AS later
INNER JOIN `device_port` AS earlier
  ON earlier.device_id = later.device_id
 AND earlier.port_no = later.port_no
 AND earlier.deleted_at IS NULL
 AND later.deleted_at IS NULL
 AND earlier.id < later.id
SET later.deleted_at = UTC_TIMESTAMP(3)
WHERE later.deleted_at IS NULL;

ALTER TABLE `device_port`
  ADD COLUMN `live_device_id` varchar(64) COLLATE utf8mb4_unicode_ci
    GENERATED ALWAYS AS (IF(`deleted_at` IS NULL, `device_id`, NULL)) STORED
    COMMENT '未删除记录的设备编号；已软删为 NULL，与端口号共同约束有效端口唯一',
  ADD COLUMN `live_port_no` tinyint unsigned
    GENERATED ALWAYS AS (IF(`deleted_at` IS NULL, `port_no`, NULL)) STORED
    COMMENT '未删除记录的端口号；已软删为 NULL，与设备编号共同约束有效端口唯一',
  ADD UNIQUE KEY `uk_live_device_port` (`live_device_id`, `live_port_no`),
  DROP INDEX `uk_device_port`;

-- +goose Down

-- 若软删后已重建同一设备端口，须先消除重复，再恢复覆盖全部行的 uk_device_port。
ALTER TABLE `device_port`
  DROP INDEX `uk_live_device_port`,
  DROP COLUMN `live_port_no`,
  DROP COLUMN `live_device_id`,
  ADD UNIQUE KEY `uk_device_port` (`device_id`, `port_no`);
