package repo

import (
	"context"
	"errors"
	"strings"
	"testing"

	"greentravelpoints/internal/app"
)

// 第三轮代码审查（P3）新增用例：批次过期不可复活、运营取消、调账上限、
// 过期清算审计、对账 frozen 合法性。全部走真库（REPO_TEST_DSN），未设置时由
// newTestStore 统一跳过。

// TestCancelOrderDoesNotReviveExpiredBatch：兑换消耗过的批次在取消时已过期，
// 不能因为退款就"复活"，差额必须新建批次（P0-2）。
func TestCancelOrderDoesNotReviveExpiredBatch(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	order, _, err := store.CreateOrder(ctx, newOrderInput())
	if err != nil {
		t.Fatalf("下单失败: %v", err)
	}
	// 下单后：余额 700，批次 9001 剩 100、批次 9002 仍 600。
	// 把原批次改成已过期（模拟"过期后才来取消"）。
	mustExec(t, store.db,
		`UPDATE point_batch SET expires_at = DATE_SUB(NOW(3), INTERVAL 1 DAY) WHERE id = ?`, testBatchOld)

	cancelled, err := store.CancelOrder(ctx, testUserID, order.ID, "过期后取消")
	if err != nil {
		t.Fatalf("取消订单失败: %v", err)
	}
	if cancelled.Status != "CANCELLED" {
		t.Fatalf("订单状态 = %q，期望 CANCELLED", cancelled.Status)
	}

	// 过期批次不能被回填：剩余量仍是 100，也不会被置回 ACTIVE。
	gotRemaining := mustQueryInt(t, store.db,
		`SELECT remaining FROM point_batch WHERE id = ?`, testBatchOld)
	if gotRemaining != 100 {
		t.Fatalf("过期批次 remaining = %d，期望 100（不得复活）", gotRemaining)
	}
	// 退款 300 全部落到新批次上，有效期重新计算（现在 + points_expire_days）。
	newBatchRemaining := mustQueryInt(t, store.db,
		`SELECT COALESCE(SUM(remaining), 0) FROM point_batch
		 WHERE account_id = ? AND id NOT IN (?, ?) AND status = 'ACTIVE'`,
		testAccountID, testBatchOld, testBatchNew)
	if newBatchRemaining != 300 {
		t.Fatalf("新批次 remaining = %d，期望 300", newBatchRemaining)
	}
	if got := mustQueryInt(t, store.db,
		`SELECT COUNT(*) FROM point_batch WHERE account_id = ? AND id NOT IN (?, ?) AND expires_at > NOW(3)`,
		testAccountID, testBatchOld, testBatchNew); got != 1 {
		t.Fatalf("期望恰好 1 个新批次，实际 %d", got)
	}
	// 余额回到 1000，批次恒等式仍然成立。
	if got := mustQueryInt(t, store.db,
		`SELECT balance FROM point_account WHERE id = ?`, testAccountID); got != 1000 {
		t.Fatalf("余额 = %d，期望 1000", got)
	}
	assertBatchLedgerBalanced(t, store.db)
}

// TestAdminCancelOrderRefundsAndWritesAudit：运营取消 PAID 订单要退款、回补库存并写 ORDER_CANCEL 审计（P2-21）。
func TestAdminCancelOrderRefundsAndWritesAudit(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	order, _, err := store.CreateOrder(ctx, newOrderInput())
	if err != nil {
		t.Fatalf("下单失败: %v", err)
	}
	if _, err := store.TransitionOrder(ctx, order.ID, "PAID", "商户确认"); err != nil {
		t.Fatalf("确认订单失败: %v", err)
	}

	cancelled, err := store.AdminCancelOrder(ctx, testOperatorID, order.ID, "用户申请退款")
	if err != nil {
		t.Fatalf("运营取消失败: %v", err)
	}
	if cancelled.Status != "CANCELLED" || cancelled.CancelReason != "用户申请退款" {
		t.Fatalf("取消结果不符: %+v", cancelled)
	}
	if got := mustQueryInt(t, store.db,
		`SELECT balance FROM point_account WHERE id = ?`, testAccountID); got != 1000 {
		t.Fatalf("退款后余额 = %d，期望 1000", got)
	}
	if got := mustQueryInt(t, store.db,
		`SELECT stock FROM product_sku WHERE id = ?`, testSKUID); got != 10 {
		t.Fatalf("回补后库存 = %d，期望 10", got)
	}
	// 审计：动作、操作人、金额、前后状态、理由都要落库。
	var action, before, after, reason string
	var operator, amount int64
	if err := store.db.QueryRow(
		`SELECT operator_id, action, amount, before_value, after_value, reason
		 FROM audit_log WHERE target_type = 'redeem_order' AND target_id = ?`, order.ID,
	).Scan(&operator, &action, &amount, &before, &after, &reason); err != nil {
		t.Fatalf("查审计失败: %v", err)
	}
	if operator != testOperatorID || action != "ORDER_CANCEL" || amount != order.PointsSpent {
		t.Fatalf("审计字段不符: operator=%d action=%s amount=%d", operator, action, amount)
	}
	if before != "PAID" || after != "CANCELLED" || reason != "用户申请退款" {
		t.Fatalf("审计前后值不符: before=%s after=%s reason=%s", before, after, reason)
	}
	// 取消后仍应留下一笔 ORDER_CANCELLED 事件供通知消费方。
	if got := mustQueryInt(t, store.db,
		`SELECT COUNT(*) FROM event_outbox WHERE topic = 'OrderCancelled' AND dispatched_at IS NULL`); got != 1 {
		t.Fatalf("期望 1 条未投递的 OrderCancelled 事件，实际 %d", got)
	}
}

// TestAdminCancelOrderRejectsPending：PENDING 单属于用户自助取消范围，运营接口应返回非法流转。
func TestAdminCancelOrderRejectsPending(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	order, _, err := store.CreateOrder(ctx, newOrderInput())
	if err != nil {
		t.Fatalf("下单失败: %v", err)
	}
	if _, err := store.AdminCancelOrder(ctx, testOperatorID, order.ID, "越权取消"); !errors.Is(err, app.ErrIllegalTransition) {
		t.Fatalf("PENDING 单期望 ErrIllegalTransition，实际 %v", err)
	}
	if got := mustQueryInt(t, store.db,
		`SELECT balance FROM point_account WHERE id = ?`, testAccountID); got != 700 {
		t.Fatalf("失败取消不应退款，余额 = %d，期望 700", got)
	}
	if got := mustQueryInt(t, store.db, `SELECT COUNT(*) FROM audit_log`); got != 0 {
		t.Fatalf("失败取消不应写审计，实际 %d 条", got)
	}
	// 缺理由/操作人缺失属于参数错误。
	if _, err := store.AdminCancelOrder(ctx, testOperatorID, order.ID, "  "); !errors.Is(err, app.ErrInvalidInput) {
		t.Fatalf("空理由期望 ErrInvalidInput，实际 %v", err)
	}
	if _, err := store.AdminCancelOrder(ctx, 0, order.ID, "缺操作人"); !errors.Is(err, app.ErrInvalidInput) {
		t.Fatalf("缺操作人期望 ErrInvalidInput，实际 %v", err)
	}
}

// TestAdjustPointsEnforcesLimits：单笔上限 ±1,000,000、调减不能超过余额（批次不足整笔回滚）。
func TestAdjustPointsEnforcesLimits(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	cases := []struct {
		name   string
		amount int64
		want   error
	}{
		{"超过单笔上限", app.MaxAdjustAmount + 1, app.ErrInvalidInput},
		{"低于单笔下限", -app.MaxAdjustAmount - 1, app.ErrInvalidInput},
		{"调减超过余额", -1001, app.ErrInsufficientPoints},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := store.AdjustPoints(ctx, testOperatorID, app.AdjustPointsInput{
				UserID: testUserID, Amount: tc.amount, Reason: "限额用例",
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("amount=%d 期望 %v，实际 %v", tc.amount, tc.want, err)
			}
		})
	}
	if got := mustQueryInt(t, store.db,
		`SELECT balance FROM point_account WHERE id = ?`, testAccountID); got != 1000 {
		t.Fatalf("失败调账不应改余额，实际 %d", got)
	}
	if got := mustQueryInt(t, store.db, `SELECT COUNT(*) FROM audit_log`); got != 0 {
		t.Fatalf("失败调账不应写审计，实际 %d 条", got)
	}
	// 边界值本身可以通过。
	if _, err := store.AdjustPoints(ctx, testOperatorID, app.AdjustPointsInput{
		UserID: testUserID, Amount: app.MaxAdjustAmount, Reason: "边界调增",
	}); err != nil {
		t.Fatalf("±上限本身应允许，实际 %v", err)
	}
}

// TestExpirePointsWritesAudit：过期清算要写 POINTS_EXPIRE 审计（操作人/总积分/前后余额/理由）。
func TestExpirePointsWritesAudit(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	mustExec(t, store.db,
		`UPDATE point_batch SET expires_at = DATE_SUB(NOW(3), INTERVAL 1 DAY)`)
	res, err := store.ExpirePoints(ctx, testOperatorID, "月末清算过期积分")
	if err != nil {
		t.Fatalf("过期清算失败: %v", err)
	}
	if res.Batches != 2 || res.Points != 1000 || res.Accounts != 1 {
		t.Fatalf("清算结果不符: %+v", res)
	}
	var operator, amount int64
	var action, targetType, targetKey, before, after, reason string
	if err := store.db.QueryRow(
		`SELECT operator_id, action, target_type, target_key, amount, before_value, after_value, reason
		 FROM audit_log WHERE action = 'POINTS_EXPIRE'`,
	).Scan(&operator, &action, &targetType, &targetKey, &amount, &before, &after, &reason); err != nil {
		t.Fatalf("查过期审计失败: %v", err)
	}
	if operator != testOperatorID || amount != 1000 {
		t.Fatalf("审计操作人/金额不符: operator=%d amount=%d", operator, amount)
	}
	if targetType != "points_expire" || !strings.Contains(targetKey, "batches=2") || !strings.Contains(targetKey, "accounts=1") {
		t.Fatalf("审计对象不符: type=%s key=%s", targetType, targetKey)
	}
	if before != "1000" || after != "0" || reason != "月末清算过期积分" {
		t.Fatalf("审计前后值不符: before=%s after=%s reason=%s", before, after, reason)
	}

	// 没有可清算批次时不写审计（避免定时任务刷日志）。
	if _, err := store.ExpirePoints(ctx, testOperatorID, "重复清算"); err != nil {
		t.Fatalf("第二次清算应幂等成功，实际 %v", err)
	}
	if got := mustQueryInt(t, store.db, `SELECT COUNT(*) FROM audit_log WHERE action = 'POINTS_EXPIRE'`); got != 1 {
		t.Fatalf("空清算不应新增审计，实际 %d 条", got)
	}
}

// TestExpirePointsSystemWritesSystemAudit：后台常驻任务走同一段清算逻辑，
// 审计必须记 operator_id=0（系统）与固定理由，且第二次（无批次）不重复写。
func TestExpirePointsSystemWritesSystemAudit(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	mustExec(t, store.db,
		`UPDATE point_batch SET expires_at = DATE_SUB(NOW(3), INTERVAL 1 DAY)`)
	res, err := store.ExpirePointsSystem(ctx)
	if err != nil {
		t.Fatalf("系统过期清算失败: %v", err)
	}
	if res.Batches != 2 || res.Points != 1000 || res.Accounts != 1 {
		t.Fatalf("清算结果不符: %+v", res)
	}

	var operator, amount int64
	var action, targetKey, reason string
	if err := store.db.QueryRow(
		`SELECT operator_id, action, target_key, amount, reason
		   FROM audit_log WHERE action = 'POINTS_EXPIRE'`,
	).Scan(&operator, &action, &targetKey, &amount, &reason); err != nil {
		t.Fatalf("查系统清算审计失败: %v", err)
	}
	if operator != 0 {
		t.Fatalf("系统清算审计操作人应为 0，实际 %d", operator)
	}
	if amount != 1000 || !strings.Contains(targetKey, "batches=2") {
		t.Fatalf("审计金额/对象不符: amount=%d key=%s", amount, targetKey)
	}
	if reason != "系统定时清算过期积分" {
		t.Fatalf("系统清算审计理由不符: %q", reason)
	}
	if got := mustQueryInt(t, store.db,
		`SELECT balance FROM point_account WHERE id = ?`, testAccountID); got != 0 {
		t.Fatalf("清算后余额应为 0，实际 %d", got)
	}

	// 没有可清算批次时再跑一次：幂等成功且不新增审计（定时任务不该刷日志）。
	if _, err := store.ExpirePointsSystem(ctx); err != nil {
		t.Fatalf("第二次系统清算应幂等成功，实际 %v", err)
	}
	if got := mustQueryInt(t, store.db, `SELECT COUNT(*) FROM audit_log WHERE action = 'POINTS_EXPIRE'`); got != 1 {
		t.Fatalf("空清算不应新增审计，实际 %d 条", got)
	}
	assertBatchLedgerBalanced(t, store.db)
}

// TestReconcileReportsFrozenAnomalies：冻结积分落到 [0, balance] 之外要被对账点名（P1-11）。
func TestReconcileReportsFrozenAnomalies(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// 库里对 frozen 有 CHECK 约束（>=0 且 <=balance），这里临时放开以验证对账的兜底判断：
	// 约束本身也会挡住写入，但历史数据/手工改库仍可能绕过，对账要能点名。
	mustExec(t, store.db,
		`ALTER TABLE point_account DROP CHECK ck_point_account_nonneg, DROP CHECK ck_point_account_frozen`)
	t.Cleanup(func() {
		mustExec(t, store.db, `UPDATE point_account SET frozen = 0`)
		mustExec(t, store.db,
			`ALTER TABLE point_account
			   ADD CONSTRAINT ck_point_account_nonneg CHECK (balance >= 0 AND frozen >= 0),
			   ADD CONSTRAINT ck_point_account_frozen CHECK (frozen <= balance)`)
	})

	mustExec(t, store.db, `UPDATE point_account SET frozen = -5 WHERE id = ?`, testAccountID)
	res, err := store.ReconcilePoints(ctx)
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(res.Mismatches) != 1 || !strings.Contains(res.Mismatches[0].Reason, "FROZEN_NEGATIVE") {
		t.Fatalf("期望报 FROZEN_NEGATIVE，实际 %+v", res.Mismatches)
	}
	if res.Mismatches[0].Frozen != -5 {
		t.Fatalf("返回 frozen = %d，期望 -5", res.Mismatches[0].Frozen)
	}

	mustExec(t, store.db, `UPDATE point_account SET frozen = 2000 WHERE id = ?`, testAccountID)
	res, err = store.ReconcilePoints(ctx)
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(res.Mismatches) != 1 || !strings.Contains(res.Mismatches[0].Reason, "FROZEN_EXCEEDS_BALANCE") {
		t.Fatalf("期望报 FROZEN_EXCEEDS_BALANCE，实际 %+v", res.Mismatches)
	}

	mustExec(t, store.db, `UPDATE point_account SET frozen = 0 WHERE id = ?`, testAccountID)
	res, err = store.ReconcilePoints(ctx)
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if !res.OK || len(res.Mismatches) != 0 {
		t.Fatalf("恢复后应一致，实际 %+v", res.Mismatches)
	}
}

// TestCancelOrderAfterBatchConsumedCreatesNewBatch：批次被扣空后状态是 CONSUMED，
// 取消订单不能把 CONSUMED 改回 ACTIVE（那会凭空造出积分），退款应落到新批次上，
// 有效期按 points_expire_days 重算（P0-2 的边界分支）。
func TestCancelOrderAfterBatchConsumedCreatesNewBatch(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// 把 SKU 价格调到 400，正好扣空先到期的批次 9001（400 分）。
	mustExec(t, store.db, `UPDATE product_sku SET points_price = 400 WHERE id = ?`, testSKUID)
	order, _, err := store.CreateOrder(ctx, newOrderInput())
	if err != nil {
		t.Fatalf("下单失败: %v", err)
	}
	var status string
	if err := store.db.QueryRow(
		`SELECT status FROM point_batch WHERE id = ?`, testBatchOld).Scan(&status); err != nil {
		t.Fatalf("查批次状态失败: %v", err)
	}
	if status != "CONSUMED" || mustQueryInt(t, store.db,
		`SELECT remaining FROM point_batch WHERE id = ?`, testBatchOld) != 0 {
		t.Fatalf("批次 9001 未扣空: status=%s", status)
	}
	if got := mustQueryInt(t, store.db,
		`SELECT balance FROM point_account WHERE id = ?`, testAccountID); got != 600 {
		t.Fatalf("下单后余额 = %d，期望 600", got)
	}

	if _, err := store.CancelOrder(ctx, testUserID, order.ID, "扣空后取消"); err != nil {
		t.Fatalf("取消订单失败: %v", err)
	}

	// CONSUMED 批次保持原样：remaining 仍为 0，不得被改回 ACTIVE。
	if err := store.db.QueryRow(
		`SELECT status FROM point_batch WHERE id = ?`, testBatchOld).Scan(&status); err != nil {
		t.Fatalf("查批次状态失败: %v", err)
	}
	if status != "CONSUMED" {
		t.Fatalf("扣空批次状态 = %q，期望保持 CONSUMED", status)
	}
	if got := mustQueryInt(t, store.db,
		`SELECT remaining FROM point_batch WHERE id = ?`, testBatchOld); got != 0 {
		t.Fatalf("扣空批次 remaining = %d，期望 0", got)
	}

	// 400 分退款全部落到一个新批次上，且有效期晚于 9002。
	if got := mustQueryInt(t, store.db,
		`SELECT COALESCE(SUM(remaining), 0) FROM point_batch
		 WHERE account_id = ? AND id NOT IN (?, ?) AND status = 'ACTIVE'`,
		testAccountID, testBatchOld, testBatchNew); got != 400 {
		t.Fatalf("新批次 remaining = %d，期望 400", got)
	}
	if got := mustQueryInt(t, store.db,
		`SELECT COUNT(*) FROM point_batch WHERE account_id = ? AND id NOT IN (?, ?)`, testAccountID,
		testBatchOld, testBatchNew); got != 1 {
		t.Fatalf("期望恰好 1 个新批次，实际 %d", got)
	}
	if got := mustQueryInt(t, store.db,
		`SELECT balance FROM point_account WHERE id = ?`, testAccountID); got != 1000 {
		t.Fatalf("退款后余额 = %d，期望 1000", got)
	}
	assertBatchLedgerBalanced(t, store.db)
}
