package repo

import (
	"context"
	"math"
	"testing"
	"time"

	"greentravelpoints/internal/app"
)

func TestSummaryTravelOnlyWithUTCSession(t *testing.T) {
	store := newTestStore(t)
	store.db.SetMaxOpenConns(1)
	mustExec(t, store.db, "SET SESSION time_zone = '+00:00'")
	now := time.Now()
	today := startOfDay(now)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	// 「本月但不是今天」的样本时刻：默认取本月 2 日 00:00，若今天正好是 2 日则取 3 日。
	// 不能直接取 today+1：月末那天会落到下个月，本月口径会少算（2026-11-30 CI 即因此失败）。
	monthOnly := month.AddDate(0, 0, 1)
	if monthOnly.Day() == now.Day() {
		monthOnly = month.AddDate(0, 0, 2)
	}
	if monthOnly.Month() != now.Month() || startOfDay(monthOnly).Equal(today) {
		t.Fatalf("monthOnly=%v 不在本月或落在今天，用例构造有误", monthOnly)
	}
	mustExec(t, store.db, "UPDATE point_txn SET occurred_at = ? WHERE account_id = ?", month.AddDate(0, -1, 0), testAccountID)
	mustExec(t, store.db, `INSERT INTO point_txn
		(account_id, txn_type, amount, balance_after, biz_ref_type, biz_ref_id, occurred_at)
		VALUES (?, 'TRAVEL', 10, 1010, 'trip_record', 9101, ?),
		       (?, 'ADJUST', 100, 1110, 'audit_log', 9102, ?),
		       (?, 'TRAVEL', 20, 1130, 'trip_record', 9103, ?),
		       (?, 'TRAVEL', 30, 1160, 'trip_record', 9104, ?)`,
		testAccountID, now, testAccountID, now, testAccountID, monthOnly,
		testAccountID, month.Add(-time.Millisecond))

	summary, err := store.Summary(context.Background(), testUserID)
	if err != nil || summary.EarnedToday != 10 || summary.EarnedThisMonth != 30 {
		t.Fatalf("summary=%+v err=%v; want today=10 month=30", summary, err)
	}
}

func TestSummaryAndDailyCarbonUseApplicationDayWithUTCDatabase(t *testing.T) {
	store := newTestStore(t)
	store.db.SetMaxOpenConns(1)
	mustExec(t, store.db, "SET SESSION time_zone = '+00:00'")
	mustExec(t, store.db,
		"UPDATE point_txn SET occurred_at = DATE_SUB(NOW(3), INTERVAL 2 DAY) WHERE account_id = ?", testAccountID)

	now := time.Now()
	yesterday := now.AddDate(0, 0, -1)
	trip, err := store.CreateTrip(context.Background(), app.CreateTripInput{
		UserID: testUserID, Mode: "walk", DistanceKm: 0.1,
		TraveledAt: yesterday,
	})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := store.Summary(context.Background(), testUserID)
	if err != nil {
		t.Fatal(err)
	}
	points, err := store.DailyCarbon(context.Background(), testUserID, 7)
	if err != nil {
		t.Fatal(err)
	}
	var todayGrams, yesterdayGrams float64
	for _, point := range points {
		switch point.Date {
		case startOfDay(now).Format("2006-01-02"):
			todayGrams = point.Grams
		case startOfDay(yesterday).Format("2006-01-02"):
			yesterdayGrams = point.Grams
		}
	}
	if summary.EarnedToday != 0 || todayGrams != 0 || math.Abs(yesterdayGrams-trip.CarbonSavedGrams) > 0.000501 {
		t.Fatalf("summary=%+v today=%v yesterday=%v trip=%+v",
			summary, todayGrams, yesterdayGrams, trip)
	}
}

func TestTripTimestampsUseApplicationClock(t *testing.T) {
	store := newTestStore(t)
	store.db.SetMaxOpenConns(1)
	mustExec(t, store.db, "SET SESSION time_zone = '+00:00'")
	ctx := context.Background()
	before := time.Now().Add(-time.Second)
	mustExec(t, store.db, "UPDATE point_txn SET occurred_at = ? WHERE account_id = ?",
		startOfDay(before).AddDate(0, 0, -1), testAccountID)
	trip, err := store.CreateTrip(ctx, app.CreateTripInput{
		UserID: testUserID, Mode: "walk", DistanceKm: 10,
		TraveledAt: before.Add(-time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	var computed, occurred time.Time
	err = store.db.QueryRowContext(ctx, `
		SELECT c.computed_at, p.occurred_at FROM trip_record t
		JOIN carbon_record c ON c.trip_id = t.id
		JOIN point_txn p ON p.biz_ref_type = 'trip_record' AND p.biz_ref_id = t.id AND p.txn_type = 'TRAVEL'
		WHERE t.user_id = ? AND t.trip_hash = ?`,
		testUserID, hashTrip(testUserID, "walk", 10, before.Add(-time.Minute))).Scan(&computed, &occurred)
	if err != nil || computed.Before(before) || occurred.Before(before) || !computed.Equal(occurred) {
		t.Fatalf("trip=%+v computed=%v occurred=%v err=%v", trip, computed, occurred, err)
	}
}

func TestDailyCarbonYearWindow(t *testing.T) {
	store := newTestStore(t)
	points, err := store.DailyCarbon(context.Background(), testUserID, 365)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 365 {
		t.Fatalf("daily carbon days = %d, want 365", len(points))
	}
}
