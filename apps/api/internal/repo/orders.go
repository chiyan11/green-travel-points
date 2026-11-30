package repo

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"greentravelpoints/internal/app"
	"greentravelpoints/internal/eventbus"
)

// orderColumns 是订单查询的固定列顺序，scanOrder 依赖该顺序。
const orderColumns = `id, user_id, order_no, product_id, sku_id, product_name, sku_name,
	points_spent, quantity, receiver, status, redeem_code, idempotency_key,
	created_at, updated_at, shipped_at, completed_at, cancelled_at, cancel_reason`

// CreateOrder 兑换下单（M7）。
//
// 事务步骤（对应 docs/uml/10-序列图-兑换下单.puml）：
//  1. 幂等键命中 → 直接返回原订单（BR-15）；
//  2. 账户行 FOR UPDATE → SKU 行 FOR UPDATE（固定顺序，避免死锁）；
//  3. 锁后复核：商品在线、库存 > 0、balance - frozen ≥ 价格、未超限兑（BR-09）；
//  4. 写订单 + REDEEM 流水 + 扣余额 + 扣库存 + 消耗积分批次；
//  5. 写 event_outbox(OrderPlaced)，提交。
//  5. 写 event_outbox(OrderCreated)，提交。
func (s *Store) CreateOrder(ctx context.Context, in app.CreateOrderInput) (app.Order, bool, error) {
	if in.IdempotencyKey != "" {
		o, err := s.findOrderByIdem(ctx, in.UserID, in.IdempotencyKey)
		if err == nil {
			return o, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return app.Order{}, false, err
		}
	}

	// 账户不存在时先建空账户。必须放在事务外：事务里先 INSERT IGNORE（共享锁）再
	// SELECT ... FOR UPDATE（升级排他锁）会在并发下单时互相等待，实测触发 MySQL 1213 死锁。
	if _, err := s.db.ExecContext(ctx,
		`INSERT IGNORE INTO point_account (user_id) VALUES (?)`, in.UserID); err != nil {
		return app.Order{}, false, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return app.Order{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var accountID, balance, frozen int64
	if err := tx.QueryRowContext(ctx,
		`SELECT id, balance, frozen FROM point_account WHERE user_id = ? FOR UPDATE`, in.UserID,
	).Scan(&accountID, &balance, &frozen); err != nil {
		return app.Order{}, false, err
	}

	// SKU 行锁：指定 skuId 就锁它，否则挑第一个有库存的 SKU。
	var skuID, productID, price int64
	var skuName string
	var stock int
	if in.SKUId > 0 {
		err = tx.QueryRowContext(ctx,
			`SELECT id, product_id, sku_name, points_price, stock
			 FROM product_sku WHERE id = ? FOR UPDATE`, in.SKUId,
		).Scan(&skuID, &productID, &skuName, &price, &stock)
	} else {
		err = tx.QueryRowContext(ctx,
			`SELECT id, product_id, sku_name, points_price, stock
			 FROM product_sku WHERE product_id = ? AND stock > 0
			 ORDER BY id ASC LIMIT 1 FOR UPDATE`, in.ProductID,
		).Scan(&skuID, &productID, &skuName, &price, &stock)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 指定 SKU 却查不到：SKU 本身不存在，不是“库存不足”。
			if in.SKUId > 0 {
				return app.Order{}, false, app.ErrNotFound
			}
			// 按商品挑 SKU 却无行：先区分“商品不存在”和“商品存在但无库存”，
			// 避免把 404 误报成 409 OUT_OF_STOCK（DEF-02）。
			var exists int
			if perr := tx.QueryRowContext(ctx,
				`SELECT 1 FROM product WHERE id = ?`, in.ProductID).Scan(&exists); perr != nil {
				if errors.Is(perr, sql.ErrNoRows) {
					return app.Order{}, false, app.ErrNotFound
				}
				return app.Order{}, false, perr
			}
			return app.Order{}, false, app.ErrOutOfStock
		}
		return app.Order{}, false, err
	}
	if in.ProductID > 0 && productID != in.ProductID {
		return app.Order{}, false, app.ErrNotFound
	}

	// 锁后复核：商品必须在线。
	var productName, productStatus string
	var limitPerUser int
	if err := tx.QueryRowContext(ctx,
		`SELECT name, status, limit_per_user FROM product WHERE id = ?`, productID,
	).Scan(&productName, &productStatus, &limitPerUser); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return app.Order{}, false, app.ErrProductOffline
		}
		return app.Order{}, false, err
	}
	if productStatus != "ONLINE" {
		return app.Order{}, false, app.ErrProductOffline
	}
	if stock <= 0 {
		return app.Order{}, false, app.ErrOutOfStock
	}
	if balance-frozen < price {
		return app.Order{}, false, app.ErrInsufficientPoints
	}
	if limitPerUser > 0 {
		var used int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM redeem_order
			 WHERE user_id = ? AND product_id = ? AND status <> 'CANCELLED'`,
			in.UserID, productID).Scan(&used); err != nil {
			return app.Order{}, false, err
		}
		if used >= int64(limitPerUser) {
			return app.Order{}, false, app.ErrLimitExceeded
		}
	}

	newBalance := balance - price
	now := time.Now()

	var orderID int64
	var orderNo string
	inserted := false
	// 订单号/核销码由随机数生成，唯一键仍可能碰撞：最多重试 3 次，
	// 幂等键冲突则按 BR-15 回读原订单。
	for attempt := 0; attempt < 3; attempt++ {
		orderNo, err = newOrderNo(now)
		if err != nil {
			return app.Order{}, false, err
		}
		redeemCode, cerr := newRedeemCode()
		if cerr != nil {
			return app.Order{}, false, cerr
		}
		res, ierr := tx.ExecContext(ctx,
			`INSERT INTO redeem_order
			   (order_no, user_id, product_id, sku_id, product_name, sku_name,
			    points_spent, receiver, status, redeem_code, idempotency_key)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'PENDING', ?, ?)`,
			orderNo, in.UserID, productID, skuID, productName, skuName,
			price, in.Receiver, redeemCode, nullableString(in.IdempotencyKey))
		if ierr == nil {
			orderID, ierr = res.LastInsertId()
			if ierr != nil {
				return app.Order{}, false, ierr
			}
			inserted = true
			break
		}
		// 并发下同一幂等键只会有一个成功，另一个回读原订单（BR-15）。
		if isDuplicate(ierr) && in.IdempotencyKey != "" {
			_ = tx.Rollback()
			if o, ferr := s.findOrderByIdem(ctx, in.UserID, in.IdempotencyKey); ferr == nil {
				return o, true, nil
			}
			return app.Order{}, false, ierr
		}
		if isDuplicate(ierr) {
			continue // 订单号或核销码碰撞：换一组随机值重试
		}
		return app.Order{}, false, ierr
	}
	if !inserted {
		return app.Order{}, false, fmt.Errorf("%w: 订单号连续冲突，请重试", app.ErrConflict)
	}

	redeemRes, err := tx.ExecContext(ctx,
		`INSERT INTO point_txn
		   (account_id, txn_type, amount, balance_after, biz_ref_type, biz_ref_id, occurred_at)
		 VALUES (?, 'REDEEM', ?, ?, 'redeem_order', ?, ?)`,
		accountID, -price, newBalance, orderID, now)
	if err != nil {
		return app.Order{}, false, err
	}
	redeemTxnID, err := redeemRes.LastInsertId()
	if err != nil {
		return app.Order{}, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE point_account SET balance = ?, version = version + 1 WHERE id = ?`,
		newBalance, accountID); err != nil {
		return app.Order{}, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE product_sku SET stock = stock - 1, sold_count = sold_count + 1 WHERE id = ?`,
		skuID); err != nil {
		return app.Order{}, false, err
	}
	if err := consumeBatches(ctx, tx, accountID, price, redeemTxnID); err != nil {
		return app.Order{}, false, err
	}
	if err := insertOutbox(ctx, tx, eventbus.TopicOrderPlaced, "order", orderNo, map[string]any{
	if err := insertOutbox(ctx, tx, eventbus.TopicOrderCreated, "order", orderNo, map[string]any{
		"orderNo":   orderNo,
		"userId":    in.UserID,
		"skuId":     skuID,
		"points":    price,
		"productId": productID,
	}); err != nil {
		return app.Order{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return app.Order{}, false, err
	}
	o, err := s.getOrder(ctx, orderID)
	return o, false, err
}

// ListOrders 分页返回当前用户的兑换订单（M7）。
func (s *Store) ListOrders(ctx context.Context, q app.OrderQuery) (app.Page[app.Order], error) {
	page, pageSize := normalizePage(q.Page, q.PageSize)

	where := []string{"user_id = ?"}
	args := []any{q.UserID}
	if q.Status != "" {
		where = append(where, "status = ?")
		args = append(args, strings.ToUpper(q.Status))
	}
	whereSQL := joinAnd(where)

	var total int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM redeem_order WHERE `+whereSQL, args...).Scan(&total); err != nil {
		return app.Page[app.Order]{}, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+orderColumns+` FROM redeem_order WHERE `+whereSQL+`
		 ORDER BY id DESC LIMIT ? OFFSET ?`,
		append(args, pageSize, (page-1)*pageSize)...)
	if err != nil {
		return app.Page[app.Order]{}, err
	}
	defer rows.Close()

	items := make([]app.Order, 0, pageSize)
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return app.Page[app.Order]{}, err
		}
		items = append(items, o)
	}
	if err := rows.Err(); err != nil {
		return app.Page[app.Order]{}, err
	}
	return app.Page[app.Order]{Items: items, Page: page, PageSize: pageSize, Total: total}, nil
}

// CancelOrder 取消订单（M7 / BR-12）：补 REFUND 反向流水、退余额、回补库存、
// 生成退款积分批次，并把订单置为 CANCELLED。仅 PENDING 可取消。
func (s *Store) CancelOrder(ctx context.Context, userID, orderID int64, reason string) (app.Order, error) {
	// 有效期配置必须在开事务前读取：事务内再走 s.db 会另开连接，
	// 与已持有的账户行锁互等（P2-18）。
	expireDays, err := s.pointsExpireDays(ctx)
	if err != nil {
		return app.Order{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return app.Order{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var status, orderNo string
	var points, skuID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT status, order_no, points_spent, sku_id FROM redeem_order
		 WHERE id = ? AND user_id = ? FOR UPDATE`, orderID, userID,
	).Scan(&status, &orderNo, &points, &skuID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return app.Order{}, app.ErrNotFound
		}
		return app.Order{}, err
	}
	if status != "PENDING" {
		return app.Order{}, app.ErrIllegalTransition
	}

	if err := refundAndCancel(ctx, tx, orderID, userID, points, skuID, orderNo, reason, expireDays); err != nil {
		return app.Order{}, err
	}
	if err := tx.Commit(); err != nil {
		return app.Order{}, err
	}
	return s.getOrder(ctx, orderID)
}

// refundAndCancel 在调用方事务内完成取消订单的全部账务与库存回补：
// 锁账户 → REFUND 反向流水 → 批次原路回填（过期/非 ACTIVE 的跳过，差额新建批次）
// → 退余额 → 回补库存 → 订单置 CANCELLED → 写 OrderCancelled 事件。
// 调用方负责锁单、校验状态，并在需要时补审计。
func refundAndCancel(ctx context.Context, tx *sql.Tx, orderID, userID, points, skuID int64,
	orderNo, reason string, expireDays int64) error {
	var accountID, balance int64
	if err := tx.QueryRowContext(ctx,
		`SELECT id, balance FROM point_account WHERE user_id = ? FOR UPDATE`, userID,
	).Scan(&accountID, &balance); err != nil {
		return err
	}

	now := time.Now()
	newBalance := balance + points
	res, err := tx.ExecContext(ctx,
		`INSERT INTO point_txn
		   (account_id, txn_type, amount, balance_after, biz_ref_type, biz_ref_id, occurred_at)
		 VALUES (?, 'REFUND', ?, ?, 'redeem_order', ?, ?)`,
		accountID, points, newBalance, orderID, now)
	if err != nil {
		return err
	}
	refundTxnID, err := res.LastInsertId()
	if err != nil {
		return err
	}

	// 退款优先原路回填被消耗的批次（expires_at 不变）；批次已过期/已冲正时跳过，
	// 差额按当前配置的有效期新建批次。
	restored, err := restoreBatches(ctx, tx, orderID, refundTxnID, points)
	if err != nil {
		return err
	}
	if restored < points {
		if err := insertBatch(ctx, tx, accountID, refundTxnID, points-restored,
			now.AddDate(0, 0, int(expireDays))); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE point_account SET balance = ?, version = version + 1 WHERE id = ?`,
		newBalance, accountID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE product_sku SET stock = stock + 1, sold_count = GREATEST(sold_count - 1, 0) WHERE id = ?`,
		skuID); err != nil {
		return err
	}
	cancelReason := strings.TrimSpace(reason)
	if cancelReason == "" {
		cancelReason = "用户取消"
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE redeem_order SET status = 'CANCELLED', cancelled_at = NOW(3), cancel_reason = ?
		 WHERE id = ?`, cancelReason, orderID); err != nil {
		return err
	}
	return insertOutbox(ctx, tx, eventbus.TopicOrderCancelled, "order", orderNo, map[string]any{
		"orderNo": orderNo,
		"userId":  userID,
		"points":  points,
		"reason":  cancelReason,
	})
}

func (s *Store) getOrder(ctx context.Context, id int64) (app.Order, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+orderColumns+` FROM redeem_order WHERE id = ?`, id)
	o, err := scanOrder(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return app.Order{}, app.ErrNotFound
		}
		return app.Order{}, err
	}
	return o, nil
}

func (s *Store) findOrderByIdem(ctx context.Context, userID int64, key string) (app.Order, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+orderColumns+` FROM redeem_order WHERE user_id = ? AND idempotency_key = ?`,
		userID, key)
	return scanOrder(row)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanOrder(row rowScanner) (app.Order, error) {
	var (
		o           app.Order
		idem        sql.NullString
		shippedAt   sql.NullTime
		completedAt sql.NullTime
		cancelledAt sql.NullTime
	)
	if err := row.Scan(&o.ID, &o.UserID, &o.OrderNo, &o.ProductID, &o.SKUId, &o.ProductName, &o.SKUName,
		&o.PointsSpent, &o.Quantity, &o.Receiver, &o.Status, &o.RedeemCode, &idem,
		&o.CreatedAt, &o.UpdatedAt, &shippedAt, &completedAt, &cancelledAt, &o.CancelReason); err != nil {
		return app.Order{}, err
	}
	if shippedAt.Valid {
		o.ShippedAt = &shippedAt.Time
	}
	if completedAt.Valid {
		o.CompletedAt = &completedAt.Time
	}
	if cancelledAt.Valid {
		o.CancelledAt = &cancelledAt.Time
	}
	return o, nil
}

func insertOutbox(ctx context.Context, tx *sql.Tx, topic, aggregateType, aggregateID string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO event_outbox (topic, aggregate_type, aggregate_id, payload)
		 VALUES (?, ?, ?, ?)`, topic, aggregateType, aggregateID, raw)
	return err
}

// pointsExpireDays 读取新批次的默认有效期（天）。
// 必须在事务外调用：事务内再走 s.db 会另开一条连接，与已持有的账户行锁互等（P2-18）；
// 配置缺失或非法时返回明确错误，不静默回退 365。
func (s *Store) pointsExpireDays(ctx context.Context) (int64, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT config_value FROM sys_config WHERE config_key = 'points_expire_days'`,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("系统参数 points_expire_days 缺失，无法计算批次有效期")
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("系统参数 points_expire_days 非法（%q），应为正整数", raw)
	}
	return n, nil
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// newOrderNo 生成订单号：RO + yyyyMMddHHmmss + 8 字节随机（hex 16 位），共 32 位，
// 恰好填满 redeem_order.order_no VARCHAR(32)。同一秒内也有 2^64 种取值，
// 唯一键冲突时由 CreateOrder 换随机值重试。
func newOrderNo(now time.Time) (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("生成订单号失败: %w", err)
	}
	return fmt.Sprintf("RO%s%s", now.Format("20060102150405"), hex.EncodeToString(buf[:])), nil
}

// newRedeemCode 生成 10 位核销码（去掉易混淆的 0/O/1/I，字母表长度 32 可整除 256，
// 取模不引入偏差）；rand 失败返回错误而不是零值。
func newRedeemCode() (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	var buf [10]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("生成核销码失败: %w", err)
	}
	out := make([]byte, len(buf))
	for i, b := range buf {
		out[i] = alphabet[int(b)%len(alphabet)]
	}
	return string(out), nil
}
