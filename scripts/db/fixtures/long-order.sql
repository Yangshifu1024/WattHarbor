-- 隔离三库测试从已付款、已收到 START 的在充订单开始。两库写入在同一个事务可见。
SET time_zone = '+00:00';
SET SESSION cte_max_recursion_depth = 11000;
-- 脚本传入 Central 扫描时钟的 Unix 秒，四秒前的最终心跳在整个装载期间保持同一业务时刻。
SET @start = FROM_UNIXTIME(@scan_unix) - INTERVAL 2601 MINUTE - INTERVAL 4 SECOND;
SET @month = UTC_DATE() - INTERVAL (DAYOFMONTH(UTC_DATE()) - 1) DAY;
SET @periods = JSON_ARRAY(JSON_OBJECT('end_minute',1440,'tiers',JSON_ARRAY(
    JSON_OBJECT('max_watts',100,'electric_cents',60),JSON_OBJECT('max_watts',9990,'electric_cents',180))));
SET @package = JSON_OBJECT('id',1,'name','预付','mode','amount','price_cents',5000);
SET @scheme = JSON_OBJECT('name','两天功率方案','packages',JSON_ARRAY(CAST(@package AS JSON)),
    'amount',JSON_OBJECT('algorithm','server_realtime_power','periods',CAST(@periods AS JSON)),
    'policy',JSON_OBJECT('max_minutes',2880,'free_minutes',2600));
SET @spec = JSON_OBJECT('mode','server_realtime_power','scheme',CAST(@scheme AS JSON),
    'free_minutes',2600,'time_charge',JSON_OBJECT('max_minutes',2880),
    'electric',JSON_OBJECT('basis','realtime_power','periods',CAST(@periods AS JSON)));
SET @snapshot = JSON_OBJECT('rule',JSON_OBJECT('rule_id',1,'station_id',1,'version',1,'spec',CAST(@spec AS JSON)),
    'offer',JSON_OBJECT('id',1,'package_id',1,'station_id',1,'name','预付','mode','amount','price_cents',5000,'duration_minutes',0));
SET @id = 91751001, @board = 'long-order-fixture', @order_no = 'C91751001', @command = UUID();
START TRANSACTION;
INSERT INTO central_db.payment_order (id,order_no,biz_type,biz_id,user_id,pay_method,total_cents,paid_cents,status,created_month)
    VALUES (@id,'P91751001','charge',@id,@id,'wechat',5000,5000,'paid',@month);
INSERT INTO central_db.charge_order (id,order_no,user_id,device_id,port_no,port_code,payment_order_id,business_status,payment_status,started_at,created_month)
    VALUES (@id,@order_no,@id,@board,1,'fixture-1',@id,'charging','paid',@start,@month);
INSERT INTO central_db.charge_order_pricing (charge_order_id,payment_intent_id,user_id,port_code,pricing_snapshot)
    VALUES (@id,UUID(),@id,'fixture-1',CAST(@snapshot AS JSON));
INSERT INTO central_db.charge_start_receipt (charge_order_id,command_id,success,port_id,order_no,device_id,port_no,occurred_at)
    VALUES (@id,@command,1,@id,@order_no,@board,1,@start);
INSERT INTO central_db.active_port_charge (port_id,device_id,port_no,charge_order_id,user_id,started_at)
    VALUES (@id,@board,1,@id,@id,@start);
INSERT INTO gateway_db.device_port (id,device_id,port_no,port_code,status,current_order_id)
    VALUES (@id,@board,1,'fixture-1','charging',@order_no);
INSERT INTO gateway_db.charge_command (command_id,stop_command_id,charge_order_id,payment_order_id,order_no,user_id,
    device_id,port_no,port_code,port_id,owns_port,status,result_reported,ack_at,session_id,stop_session_id)
    VALUES (@command,UUID(),@id,@id,@order_no,@id,@board,1,'fixture-1',@id,1,'acked',1,@start,'010203040506','020304050607');
INSERT INTO gateway_db.device_event (event_key,protocol_name,device_id,event_type,received_at,event_json)
WITH RECURSIVE ticks(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM ticks WHERE n < 10404),
samples AS (SELECT n, TIMESTAMPADD(SECOND,n * 15,@start) AS at_time,
    JSON_OBJECT('ChargedSeconds',n*15,'ChargedMWh',n*1000,'PowerDeciWatts',IF(MOD(n,2)=0,1000,2000),
        'RemainingSecs',0,'RemainingMWh',0) AS meter FROM ticks)
SELECT SHA2(CONCAT(@board, n),256),'dc589',@board,'heartbeat',at_time,
    JSON_OBJECT('Type','heartbeat','DeviceID',@board,'ReceivedAt',DATE_FORMAT(at_time,'%Y-%m-%dT%H:%i:%sZ'),
        'ChargingPorts',JSON_ARRAY(JSON_SET(meter,'$.Port',1),JSON_SET(meter,'$.Port',2),JSON_SET(meter,'$.Port',3)))
-- 首分钟的一条心跳在最后才入库；预算扫描和 END 分页读取都会遇到这条迟到记录。
FROM samples ORDER BY CASE WHEN n=1 THEN 10405 ELSE n END;
COMMIT;
