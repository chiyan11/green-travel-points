package repo

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"greentravelpoints/internal/app"
	"greentravelpoints/internal/eventbus"
)

func TestSnapshotMigrationValidation(t *testing.T) {
	script, err := os.ReadFile("../../../../db/migrations/000008_rule_snapshot_json.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, snapshot, want string
		valid                bool
	}{
		{"normal", "carbon_per_point=100;daily_cap=500;raw_points=19;granted_points=12", "19", true},
		{"zero", "carbon_per_point=100;daily_cap=0;raw_points=0;granted_points=0", "0", true},
		{"missing", "carbon_per_point=100;daily_cap=500;granted_points=12", "", false},
		{"invalid", "carbon_per_point=100;daily_cap=500;raw_points=abc;granted_points=12", "", false},
		{"overflow", "carbon_per_point=100;daily_cap=500;raw_points=9223372036854775808;granted_points=12", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestStore(t)
			mustExec(t, store.db, `INSERT INTO carbon_record
				(trip_id, ef_base, ef_actual, carbon_saved_g, rule_snapshot, raw_points)
				VALUES (9100, 192, 0, 0, ?, 0)`, tt.snapshot)
			const validSnapshot = "carbon_per_point=100;daily_cap=500;raw_points=19;granted_points=12"
			mustExec(t, store.db, `INSERT INTO carbon_record
				(trip_id, ef_base, ef_actual, carbon_saved_g, rule_snapshot, raw_points)
				VALUES (9101, 192, 0, 0, ?, 0)`, validSnapshot)
			cfg, err := mysql.ParseDSN(os.Getenv(testDSNEnv))
			if err != nil {
				t.Fatal(err)
			}
			cfg.MultiStatements = true
			db, err := sql.Open("mysql", cfg.FormatDSN())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			_, err = db.ExecContext(context.Background(), string(script))
			if (err == nil) != tt.valid {
				t.Fatalf("migration error = %v, valid = %v", err, tt.valid)
			}
			var snapshot string
			if err := store.db.QueryRow("SELECT rule_snapshot FROM carbon_record WHERE trip_id = 9100").Scan(&snapshot); err != nil {
				t.Fatal(err)
			}
			if !tt.valid && snapshot != tt.snapshot {
				t.Fatalf("invalid snapshot changed: %q", snapshot)
			}
			if !tt.valid {
				if err := store.db.QueryRow("SELECT rule_snapshot FROM carbon_record WHERE trip_id = 9101").Scan(&snapshot); err != nil || snapshot != validSnapshot {
					t.Fatalf("valid snapshot changed after failure: %q, err=%v", snapshot, err)
				}
			}
			if tt.valid && !strings.Contains(snapshot, `"rawPoints": `+tt.want) {
				t.Fatalf("unexpected JSON snapshot: %q", snapshot)
			}
		})
	}
}

func TestStartOfDay(t *testing.T) {
	loc := time.FixedZone("CST", 8*60*60)
	now := time.Date(2026, time.November, 25, 23, 59, 59, 0, loc)
	want := time.Date(2026, time.November, 25, 0, 0, 0, 0, loc)
	if got := startOfDay(now); !got.Equal(want) || got.Location() != loc {
		t.Fatalf("startOfDay() = %v (%v), want %v (%v)", got, got.Location(), want, loc)
	}
}

func TestCreateTripConcurrentDailyCap(t *testing.T) {
	store := newTestStore(t)
	mustExec(t, store.db, "UPDATE point_txn SET occurred_at = DATE_SUB(NOW(3), INTERVAL 1 DAY) WHERE account_id = ?", testAccountID)
	mustExec(t, store.db, "UPDATE point_txn SET occurred_at = NOW(3) WHERE id = 9002")
	var wg sync.WaitGroup
	// 每条步行 100 km 得 192 分（19200 g / 100 g），三条并发合计 576 > 日上限 500：
	// 只有账户行锁把当日统计串起来，才会精确截断到 500；两条合计 384 触不到上限。
	const trips = 3
	errs := make(chan error, trips)
	start := make(chan struct{})
	now := time.Now().Add(-time.Minute).UTC().Truncate(time.Millisecond)
	for i := 0; i < trips; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := store.CreateTrip(context.Background(), app.CreateTripInput{
				UserID: testUserID, Mode: "walk", DistanceKm: 100,
				TraveledAt: now.Add(time.Duration(i) * time.Millisecond),
			})
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发上报失败: %v", err)
		}
	}
	total := mustQueryInt(t, store.db, `SELECT COALESCE(SUM(amount), 0) FROM point_txn
		WHERE account_id = ? AND txn_type = 'TRAVEL' AND occurred_at >= ? AND occurred_at < ?`,
		testAccountID, startOfDay(time.Now()), startOfDay(time.Now()).AddDate(0, 0, 1))
	if total != 500 {
		t.Fatalf("当日发放积分 = %d，期望 500", total)
	}
	assertBatchLedgerBalanced(t, store.db)
}

func TestCreateTripConcurrentDuplicate(t *testing.T) {
	store := newTestStore(t)
	input := app.CreateTripInput{
		UserID: testUserID, Mode: "walk", DistanceKm: 10,
		TraveledAt: time.Now().Add(-time.Minute).UTC().Truncate(time.Millisecond),
	}
	type result struct {
		trip app.Trip
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			trip, err := store.CreateTrip(context.Background(), input)
			results <- result{trip, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.trip.ID == "" || first.trip.ID != second.trip.ID {
		t.Fatalf("并发重放结果不一致: %+v, %+v", first, second)
	}
	if got := mustQueryInt(t, store.db, "SELECT COUNT(*) FROM trip_record WHERE user_id = ? AND trip_hash = ?",
		input.UserID, hashTrip(input.UserID, input.Mode, input.DistanceKm, input.TraveledAt)); got != 1 {
		t.Fatalf("行程数 = %d，期望 1", got)
	}
	assertBatchLedgerBalanced(t, store.db)
}

func TestTripSnapshotAndHash(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if hashTrip(1, "bus", 10.000001, now) == hashTrip(1, "bus", 10.000002, now) {
		t.Fatal("六位小数不同的距离不应产生相同行程哈希")
	}
}

func TestCreateTripIdempotentKeepsLedgerBalanced(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	// 夹具的历史发放不应占用本次上报所在自然日的积分上限。
	mustExec(t, store.db,
		"UPDATE point_txn SET occurred_at = DATE_SUB(NOW(3), INTERVAL 1 DAY) WHERE account_id = ?", testAccountID)
	mustExec(t, store.db, "UPDATE point_txn SET occurred_at = NOW(3) WHERE id = 9002")
	input := app.CreateTripInput{
		UserID: testUserID, Mode: "walk", DistanceKm: 100,
		TraveledAt: time.Now().Add(-time.Minute).UTC().Truncate(time.Millisecond),
	}

	created, err := store.CreateTrip(ctx, input)
	if err != nil {
		t.Fatalf("首次上报失败: %v", err)
	}
	if created.GrantedPoints <= 0 {
		t.Fatalf("发放积分 = %d，期望正数", created.GrantedPoints)
	}
	if created.RawPoints <= created.GrantedPoints {
		t.Fatalf("应触发每日上限: %+v", created)
	}
	mustExec(t, store.db, "UPDATE carbon_record SET rule_snapshot = 'changed-format' WHERE trip_id = (SELECT id FROM trip_record WHERE user_id = ? AND trip_hash = ?)",
		input.UserID, hashTrip(input.UserID, input.Mode, input.DistanceKm, input.TraveledAt))
	replayed, err := store.CreateTrip(ctx, input)
	if err != nil {
		t.Fatalf("幂等重放失败: %v", err)
	}
	if replayed.ID != created.ID || replayed.GrantedPoints != created.GrantedPoints || replayed.RawPoints != created.RawPoints {
		t.Fatalf("幂等重放结果不一致: created=%+v replayed=%+v", created, replayed)
	}
	list, err := store.ListTrips(ctx, app.TripQuery{UserID: input.UserID, Page: 1, PageSize: 20})
	if err != nil || len(list.Items) != 1 || list.Items[0].RawPoints != created.RawPoints || !list.Items[0].CappedByDaily {
		t.Fatalf("快照变更后的列表结果: %+v, err=%v", list, err)
	}

	tripID := mustQueryInt(t, store.db,
		"SELECT id FROM trip_record WHERE user_id = ? AND trip_hash = ?", input.UserID,
		hashTrip(input.UserID, input.Mode, input.DistanceKm, input.TraveledAt))
	if got := mustQueryInt(t, store.db,
		"SELECT COUNT(*) FROM trip_record WHERE id = ?", tripID); got != 1 {
		t.Fatalf("行程数 = %d，期望 1", got)
	}
	if got := mustQueryInt(t, store.db,
		"SELECT COUNT(*) FROM point_txn WHERE account_id = ? AND txn_type = 'TRAVEL' AND biz_ref_id = ?",
		testAccountID, tripID); got != 1 {
		t.Fatalf("行程积分流水数 = %d，期望 1", got)
	}
	if got := mustQueryInt(t, store.db, `
		SELECT COALESCE(SUM(pb.remaining), 0)
		FROM point_batch pb JOIN point_txn pt ON pt.id = pb.grant_txn_id
		WHERE pt.account_id = ? AND pt.txn_type = 'TRAVEL' AND pt.biz_ref_id = ?`,
		testAccountID, tripID); got != created.GrantedPoints {
		t.Fatalf("行程积分批次剩余 = %d，期望 %d", got, created.GrantedPoints)
	}
	if got := mustQueryInt(t, store.db, "SELECT balance FROM point_account WHERE id = ?", testAccountID); got != 1000+created.GrantedPoints {
		t.Fatalf("账户余额 = %d，期望 %d", got, 1000+created.GrantedPoints)
	}
	if got := mustQueryInt(t, store.db,
		"SELECT COUNT(*) FROM event_outbox WHERE topic = ? AND aggregate_type = 'trip'", eventbus.TopicTripVerified); got != 1 {
		t.Fatalf("行程 Outbox 事件数 = %d，期望 1", got)
	}
	assertBatchLedgerBalanced(t, store.db)
	if result, err := store.ReconcilePoints(ctx); err != nil || !result.OK {
		t.Fatalf("行程发放后积分对账不一致: %+v, err=%v", result, err)
	}
}
