package repo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"greentravelpoints/internal/app"
	"greentravelpoints/internal/eventbus"
)

// NewOutboxHandler 返回当前已接入的业务事件消费者。
//
// 行程积分和兑换账务在业务事务内已经完成，事件消费者只确认对应聚合存在。
// 因此重复投递不会再次扣分、加库存或写重复流水。
func NewOutboxHandler(store *Store) eventbus.Handler {
	return func(e eventbus.Event) error {
		switch e.Topic {
		case eventbus.TopicTripVerified:
			return store.consumeTripVerified(context.Background(), e)
		case eventbus.TopicPointsGranted:
			return consumePointsGranted(e)
		case eventbus.TopicOrderCreated,
			eventbus.TopicOrderPaid,
			eventbus.TopicOrderConfirmed,
			eventbus.TopicOrderShipped,
			eventbus.TopicOrderCancelled,
			eventbus.TopicOrderCompleted:
			return store.consumeOrderEvent(context.Background(), e)
		default:
			return fmt.Errorf("unsupported outbox topic %q", e.Topic)
		}
	}
}

func (s *Store) consumeTripVerified(ctx context.Context, e eventbus.Event) error {
	tripID, err := strconv.ParseInt(e.AggregateID, 10, 64)
	if err != nil || tripID <= 0 || e.AggregateType != "trip" {
		return fmt.Errorf("invalid trip event %d", e.ID)
	}
	var exists int
	err = s.db.QueryRowContext(ctx, "SELECT 1 FROM trip_record WHERE id = ?", tripID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return app.ErrNotFound
	}
	return err
}

func (s *Store) consumeOrderEvent(ctx context.Context, e eventbus.Event) error {
	if e.AggregateID == "" || e.AggregateType != "order" {
		return fmt.Errorf("invalid order event %d", e.ID)
	}
	var exists int
	err := s.db.QueryRowContext(ctx,
		"SELECT 1 FROM redeem_order WHERE order_no = ?", e.AggregateID,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return app.ErrNotFound
	}
	return err
}

func consumePointsGranted(e eventbus.Event) error {
	var payload struct {
		UserID        int64 `json:"userId"`
		GrantedPoints int64 `json:"grantedPoints"`
	}
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		return err
	}
	if payload.UserID <= 0 || payload.GrantedPoints < 0 {
		return fmt.Errorf("invalid points event %d", e.ID)
	}
	return nil
}
