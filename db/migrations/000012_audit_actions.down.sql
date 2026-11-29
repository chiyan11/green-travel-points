-- 000012_audit_actions.down：回退审计动作枚举（先清掉新增动作的历史行，否则 ENUM 收窄会报 1265）
-- ⚠️ 破坏性回滚：下面两条 DELETE 会永久删除 POINTS_EXPIRE / ORDER_CANCEL 审计行，
-- 回滚前先 mysqldump 备份：mysqldump --no-create-info --where="action IN ('POINTS_EXPIRE','ORDER_CANCEL')" green_travel_points audit_log > audit_backup.sql
DELETE FROM audit_log WHERE action IN ('POINTS_EXPIRE','ORDER_CANCEL');

ALTER TABLE audit_log
  MODIFY COLUMN action ENUM('ADJUST','CONFIG_UPDATE','TRAVEL_MODE_UPDATE')
    NOT NULL COMMENT '动作：人工调账/参数变更/出行方式变更';
