-- 000008: carbon_record.rule_snapshot 从「a=1;b=2;」拼串统一改写成 JSON。
-- 运行期只解析 JSON（apps/api/internal/httpserver/trips.go 的 decodeTripSnapshot），
-- 旧格式在数据层一次性改写，Go 里不留兼容分支。
-- 先检查所有旧串，任意一行异常都中止，避免部分快照不可逆地变成 0。
DROP TEMPORARY TABLE IF EXISTS tmp_000008_snapshot_validation;
CREATE TEMPORARY TABLE tmp_000008_snapshot_validation (
  valid TINYINT NOT NULL,
  CONSTRAINT chk_000008_invalid_snapshot CHECK (valid = 1)
);
INSERT INTO tmp_000008_snapshot_validation (valid)
SELECT 0
FROM carbon_record
WHERE NOT JSON_VALID(rule_snapshot)
  AND CASE
    WHEN REGEXP_LIKE(rule_snapshot,
      '^carbon_per_point=[0-9]{1,19};daily_cap=[0-9]{1,19};raw_points=[0-9]{1,19};granted_points=[0-9]{1,19};?$', 'c')
    THEN CAST(SUBSTRING_INDEX(SUBSTRING_INDEX(rule_snapshot, 'carbon_per_point=', -1), ';', 1) AS DECIMAL(19,0)) > 9223372036854775807
      OR CAST(SUBSTRING_INDEX(SUBSTRING_INDEX(rule_snapshot, 'daily_cap=', -1), ';', 1) AS DECIMAL(19,0)) > 9223372036854775807
      OR CAST(SUBSTRING_INDEX(SUBSTRING_INDEX(rule_snapshot, 'raw_points=', -1), ';', 1) AS DECIMAL(19,0)) > 9223372036854775807
      OR CAST(SUBSTRING_INDEX(SUBSTRING_INDEX(rule_snapshot, 'granted_points=', -1), ';', 1) AS DECIMAL(19,0)) > 9223372036854775807
    ELSE TRUE
  END
LIMIT 1;
DROP TEMPORARY TABLE tmp_000008_snapshot_validation;

UPDATE carbon_record
SET rule_snapshot = JSON_OBJECT(
        'carbonPerPoint', CAST(SUBSTRING_INDEX(SUBSTRING_INDEX(rule_snapshot, 'carbon_per_point=', -1), ';', 1) AS SIGNED),
        'dailyCap',       CAST(SUBSTRING_INDEX(SUBSTRING_INDEX(rule_snapshot, 'daily_cap=', -1), ';', 1) AS SIGNED),
        'rawPoints',      CAST(SUBSTRING_INDEX(SUBSTRING_INDEX(rule_snapshot, 'raw_points=', -1), ';', 1) AS SIGNED),
        'grantedPoints',  CAST(SUBSTRING_INDEX(SUBSTRING_INDEX(rule_snapshot, 'granted_points=', -1), ';', 1) AS SIGNED)
    )
WHERE rule_snapshot LIKE 'carbon_per_point=%';
