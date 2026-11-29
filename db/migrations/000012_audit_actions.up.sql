-- 000012_audit_actions：审计动作枚举补齐（P2-15 / P2-21）
-- 过期清算（POINTS_EXPIRE）与运营取消订单（ORDER_CANCEL）同样属于资金动作，
-- 必须与人工调账、参数变更一样留痕；MySQL 的 ENUM 只能通过 MODIFY 扩值。

ALTER TABLE audit_log
  MODIFY COLUMN action ENUM('ADJUST','CONFIG_UPDATE','TRAVEL_MODE_UPDATE','POINTS_EXPIRE','ORDER_CANCEL')
    NOT NULL COMMENT '动作：人工调账/参数变更/出行方式变更/积分过期清算/运营取消订单';
