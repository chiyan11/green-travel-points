-- 回滚前先检查跨用户重复 key，避免先删复合索引再因 1062 失败。
DROP TEMPORARY TABLE IF EXISTS tmp_000011_duplicate_idem;
CREATE TEMPORARY TABLE tmp_000011_duplicate_idem (
  valid TINYINT NOT NULL,
  CONSTRAINT chk_000011_no_duplicate_idem CHECK (valid = 1)
);
INSERT INTO tmp_000011_duplicate_idem (valid)
SELECT 0
FROM redeem_order
GROUP BY idempotency_key
HAVING COUNT(DISTINCT user_id) > 1
LIMIT 1;
DROP TEMPORARY TABLE tmp_000011_duplicate_idem;

-- 检查通过后才恢复全局唯一。
ALTER TABLE redeem_order
  DROP INDEX uk_order_idem,
  ADD UNIQUE KEY uk_order_idem (idempotency_key);
