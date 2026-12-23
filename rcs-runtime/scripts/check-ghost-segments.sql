-- 幽灵段巡检（Q1 多跳续段）：order_authorization 中“已规划但从未下发”的段行。
--
-- 判定口径：段行 segment_state='planned'，且不存在任何发送尝试以本段订单键作为
-- protocol_ref->>'orderId'。这类行没有对应订单报文、没有自己的发送尝试，段序号
-- 还比前一段多 1（与上一段共用同一 command_id），是“意图快照落后于执行证据”竞态
-- 留下的永久脏数据：没有任何命令会再碰它，只会把段数/列段审计口径带偏。
--
-- 用法（只读，0 行为健康）：
--   psql "$RCS_PG_URL" -f scripts/check-ghost-segments.sql
-- 命中时按 site_id/task_id 追查：同一 command_id 是否对应多个订单键（换键即幽灵段）。
--
-- 宽限：段行落库与登记发送尝试在同一次 driveIntent 内、间隔毫秒级，因此只把创建
-- 满 5 分钟的 planned 行算作可疑，避免把正常在途（尚未下发）的段误报。
WITH suspect AS (
    SELECT oa.site_id,
           oa.task_id,
           oa.step_key,
           oa.segment_seq,
           oa.order_key,
           oa.command_id,
           oa.from_node_id,
           oa.to_node_id,
           oa.created_at
      FROM rcs_core.order_authorization oa
     WHERE oa.segment_state = 'planned'
       AND oa.created_at < now() - interval '5 minutes'
       AND NOT EXISTS (
             SELECT 1
               FROM rcs_core.send_attempts sa
              WHERE sa.site_id = oa.site_id
                AND sa.protocol_ref->>'orderId' = oa.order_key)
)
SELECT s.site_id,
       s.task_id,
       s.step_key,
       s.segment_seq,
       s.order_key,
       s.command_id,
       s.from_node_id,
       s.to_node_id,
       s.created_at,
       (SELECT count(DISTINCT oa2.order_key)
          FROM rcs_core.order_authorization oa2
         WHERE oa2.site_id = s.site_id
           AND oa2.command_id = s.command_id) AS keys_of_command
  FROM suspect s
 ORDER BY s.site_id, s.created_at;
