-- 000012_audit_actions.down：回退审计动作枚举（先清掉新增动作的历史行，否则 ENUM 收窄会报 1265）
DELETE FROM audit_log WHERE action IN ('POINTS_EXPIRE','ORDER_CANCEL');

ALTER TABLE audit_log
  MODIFY COLUMN action ENUM('ADJUST','CONFIG_UPDATE','TRAVEL_MODE_UPDATE')
    NOT NULL COMMENT '动作：人工调账/参数变更/出行方式变更';
