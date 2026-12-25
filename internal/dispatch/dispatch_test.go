package dispatch

import (
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rirzoo/tomato/internal/config"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/locations"
	"github.com/rirzoo/tomato/internal/testkit"
	"github.com/rirzoo/tomato/internal/web"
)

var bg = context.Background()

type fixture struct {
	*testkit.Kit
	d     *Dispatcher
	store *locations.Store
	at    eta.Point // each test gets its own part of the map
}

var nextSpot = 0.0

func setup(t *testing.T) *fixture {
	k := testkit.New(t, "dispatch", 1)
	// Empty the line, so tests don't see each other's orders or riders.
	k.Exec(`TRUNCATE users, dispatch_jobs, offers, orders, order_events, rider_positions, restaurants, riders, menu_items, payments CASCADE`)
	k.RDB.FlushDB(bg)
	store := locations.NewStore(k.Pool, k.RDB)
	nextSpot++
	return &fixture{Kit: k, store: store, at: eta.Point{Lat: 10 + nextSpot, Lng: 77}, d: New(k.Pool, k.RDB, store, config.Config{
		OfferTTL: 30 * time.Second, UnpaidTTL: 15 * time.Minute,
		RadiusStartKm: 3, RadiusStepKm: 1, RadiusEvery: 15 * time.Second, RadiusMaxKm: 10,
	})}
}

// riderAt adds an online rider this many km north of the restaurant.
func (f *fixture) riderAt(km float64, capacity int) string {
	f.T.Helper()
	id := f.Rider(capacity)
	if err := f.store.Save(bg, id, eta.Point{Lat: f.at.Lat + km/111.2, Lng: f.at.Lng}); err != nil {
		f.T.Fatal(err)
	}
	return id
}

// readyOrder adds a READY order that is waiting for a rider.
func (f *fixture) readyOrder() string {
	f.T.Helper()
	id := f.Order(f.Customer(), f.Restaurant(f.at), "READY")
	f.inTx(func(tx pgx.Tx) error { return Enqueue(bg, tx, id) })
	return id
}

func (f *fixture) inTx(fn func(tx pgx.Tx) error) {
	f.T.Helper()
	if err := db.InTx(bg, f.Pool, fn); err != nil {
		f.T.Fatal(err)
	}
}

func (f *fixture) work() {
	f.T.Helper()
	if err := f.d.doDueWork(bg); err != nil {
		f.T.Fatal(err)
	}
}

// offerFor returns the rider and ID of the order's live offer, or "" and "".
func (f *fixture) offerFor(orderID string) (riderID, offerID string) {
	f.T.Helper()
	err := f.Pool.QueryRow(bg, `SELECT rider_id::text, id::text FROM offers
		WHERE order_id = $1 AND status IN ('PENDING', 'ACCEPTED')`, orderID).Scan(&riderID, &offerID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		f.T.Fatal(err)
	}
	return riderID, offerID
}

func (f *fixture) expire(offerID string) {
	f.Exec(`UPDATE offers SET expires_at = clock_timestamp() WHERE id = $1`, offerID)
}

func (f *fixture) count(sql string, args ...any) int {
	f.T.Helper()
	var n int
	f.Scan(&n, `SELECT count(*) FROM `+sql, args...)
	return n
}

// checkRules verifies what must hold at every moment, whatever happened before.
func (f *fixture) checkRules() {
	f.T.Helper()
	if n := f.count(`riders r WHERE slots_in_use > capacity OR slots_in_use <> (
		SELECT count(*) FROM offers f JOIN orders o ON o.id = f.order_id WHERE f.rider_id = r.id
		AND (f.status = 'PENDING' OR f.status = 'ACCEPTED' AND o.status IN ('READY', 'PICKED_UP')))`); n > 0 {
		f.T.Errorf("%d riders have a wrong slot count", n)
	}
	if n := f.count(`(SELECT order_id FROM offers WHERE status IN ('PENDING', 'ACCEPTED') GROUP BY order_id HAVING count(*) > 1)`); n > 0 {
		f.T.Errorf("%d orders have two live offers", n)
	}
	// A READY order is either waiting in line or has a live offer, never both and never neither.
	if n := f.count(`orders o WHERE status = 'READY' AND
		(EXISTS (SELECT FROM dispatch_jobs j WHERE j.order_id = o.id)) =
		(EXISTS (SELECT FROM offers f WHERE f.order_id = o.id AND f.status IN ('PENDING', 'ACCEPTED')))`); n > 0 {
		f.T.Errorf("%d ready orders are lost or handled twice", n)
	}
	if n := f.count(`orders o WHERE status = 'READY' AND (rider_id IS NOT NULL) <>
		EXISTS (SELECT FROM offers f WHERE f.order_id = o.id AND f.status = 'ACCEPTED' AND f.rider_id = o.rider_id)`); n > 0 {
		f.T.Errorf("%d orders disagree with their offer about the rider", n)
	}
}

func isConflict(err error) bool {
	var e *web.Error
	return errors.As(err, &e) && e.GetStatus() == 409
}

func TestNearestRiderWithRoomGetsTheOffer(t *testing.T) {
	f := setup(t)
	f.riderAt(2, 2)
	near := f.riderAt(0.5, 1)
	mid := f.riderAt(1, 2)
	f.riderAt(4, 2) // outside the first 3 km

	first, second := f.readyOrder(), f.readyOrder()
	f.work()
	if r, _ := f.offerFor(first); r != near {
		t.Error("the first order should go to the nearest rider")
	}
	if r, _ := f.offerFor(second); r != mid {
		t.Error("the nearest rider is full, so the second order should go to the next one")
	}
	f.checkRules()
}

func TestOfflineRiderIsSkippedAndOrderKeepsWaiting(t *testing.T) {
	f := setup(t)
	rider := f.riderAt(1, 2)
	f.RDB.ZAdd(bg, "riders:seen", redisZ(time.Now().Add(-61*time.Second), rider))
	order := f.readyOrder()
	f.work()
	if r, _ := f.offerFor(order); r != "" {
		t.Error("an offline rider got an offer")
	}
	f.checkRules() // the order is still in line
}

func TestRadiusGrowsWithTheWait(t *testing.T) {
	f := setup(t)
	for waited, want := range map[float64]float64{0: 3, 14.9: 3, 15: 4, 60: 7, 105: 10, 9999: 10} {
		if got := f.d.radius(waited); got != want {
			t.Errorf("after %v s: want %v km, got %v", waited, want, got)
		}
	}
	far := f.riderAt(5.5, 2)
	order := f.readyOrder()
	f.work()
	if r, _ := f.offerFor(order); r != "" {
		t.Fatal("5.5 km is too far for a new order")
	}
	if n := f.count(`order_events WHERE order_id = $1 AND type = 'NO_RIDER_NEARBY'`, order); n != 1 {
		t.Errorf("want one NO_RIDER_NEARBY event, got %d", n)
	}
	f.Exec(`UPDATE dispatch_jobs SET next_try_at = now(), waiting_since = now() - interval '50 seconds'`)
	f.work()
	if r, _ := f.offerFor(order); r != far {
		t.Error("after 50 s the search should reach 5.5 km")
	}
}

func TestExpiredOfferMovesOnAndLateAcceptIsRefused(t *testing.T) {
	f := setup(t)
	a, b := f.riderAt(1, 2), f.riderAt(2, 2)
	order := f.readyOrder()
	f.work()
	r, firstOffer := f.offerFor(order)
	if r != a {
		t.Fatal("rider a is nearest")
	}
	f.expire(firstOffer)
	if _, err := f.d.Accept(bg, a, firstOffer); !isConflict(err) {
		t.Errorf("late accept, before the worker noticed: want 409, got %v", err)
	}
	f.work()
	r, secondOffer := f.offerFor(order)
	if r != b {
		t.Fatal("after a missed it, b should be asked although a is nearer")
	}
	if _, err := f.d.Accept(bg, a, firstOffer); !isConflict(err) {
		t.Errorf("late accept: want 409, got %v", err)
	}
	if _, err := f.d.Accept(bg, a, secondOffer); err == nil {
		t.Error("a accepted b's offer")
	}
	// Both missed it once, so the nearest is asked again.
	f.expire(secondOffer)
	f.work()
	if r, _ := f.offerFor(order); r != a {
		t.Error("with equal misses the nearest rider should be asked again")
	}
	f.checkRules()
}

func TestAcceptTwiceGivesTheSameResult(t *testing.T) {
	f := setup(t)
	rider := f.riderAt(1, 2)
	order := f.readyOrder()
	f.work()
	_, offer := f.offerFor(order)
	for range 2 {
		if got, err := f.d.Accept(bg, rider, offer); err != nil || got != order {
			t.Fatalf("accept: %v %v", got, err)
		}
	}
	if n := f.count(`order_events WHERE order_id = $1 AND type = 'RIDER_ASSIGNED'`, order); n != 1 {
		t.Errorf("assigned %d times", n)
	}
	f.checkRules()
}

func TestReleasedRiderNeverGetsTheOrderAgain(t *testing.T) {
	f := setup(t)
	rider, admin := f.riderAt(1, 2), f.Admin()
	order := f.readyOrder()
	if err := f.d.Release(bg, order, admin); !isConflict(err) {
		t.Errorf("nobody has it yet: want 409, got %v", err)
	}
	f.work()
	_, offer := f.offerFor(order)
	f.d.Accept(bg, rider, offer)
	var before, after time.Time
	f.Scan(&before, `SELECT ready_at FROM orders WHERE id = $1`, order)
	if err := f.d.Release(bg, order, admin); err != nil {
		t.Fatal(err)
	}
	f.Scan(&after, `SELECT waiting_since FROM dispatch_jobs WHERE order_id = $1`, order)
	if !before.Equal(after) {
		t.Error("the order lost its place in line")
	}
	f.work()
	if r, _ := f.offerFor(order); r != "" {
		t.Error("the released rider was asked again")
	}
	f.checkRules()
}

func TestLongestWaitGoesFirstWhenASlotFrees(t *testing.T) {
	f := setup(t)
	rider := f.riderAt(1, 1)
	first := f.readyOrder()
	f.work()
	_, offer := f.offerFor(first)
	f.d.Accept(bg, rider, offer)
	older, newer := f.readyOrder(), f.readyOrder()
	f.work() // everyone is full: both are put off for 5 seconds
	f.Exec(`UPDATE orders SET status = 'DELIVERED' WHERE id = $1`, first)
	f.inTx(func(tx pgx.Tx) error { return FinishDelivery(bg, tx, rider) })
	if err := WakeWaiting(bg, f.Pool); err != nil {
		t.Fatal(err)
	}
	f.work() // no waiting for the 5 seconds
	if r, _ := f.offerFor(older); r != rider {
		t.Error("the order that waited longest should get the free slot")
	}
	if r, _ := f.offerFor(newer); r != "" {
		t.Error("the rider is over capacity")
	}
	f.checkRules()
}

func TestBrokenRulesAreNoticed(t *testing.T) {
	f := setup(t)
	broken := func() map[string]int {
		rows, err := f.Pool.Query(bg, brokenRules)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]int{}
		var rule string
		var n int
		if _, err := pgx.ForEachRow(rows, []any{&rule, &n}, func() error {
			if n > 0 {
				found[rule] = n
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return found
	}
	// Healthy: one offer accepted, one pending, one order still waiting.
	rider := f.riderAt(1, 2)
	first := f.readyOrder()
	f.work()
	_, offer := f.offerFor(first)
	f.d.Accept(bg, rider, offer)
	second := f.readyOrder()
	f.work()
	third := f.readyOrder()
	f.work()
	if got := broken(); len(got) > 0 {
		t.Fatalf("nothing is wrong yet: %v", got)
	}

	// The table constraints refuse the other three kinds, so these can be planted.
	f.Exec(`UPDATE riders SET slots_in_use = 1 WHERE id = $1`, rider)
	f.Exec(`UPDATE offers SET expires_at = now() - interval '11 seconds' WHERE order_id = $1 AND status = 'PENDING'`, second)
	f.Exec(`DELETE FROM dispatch_jobs WHERE order_id = $1`, third)
	want := map[string]int{"wrong_slot_count": 1, "overdue_offer": 1, "ready_but_forgotten": 1}
	if got := broken(); !maps.Equal(got, want) {
		t.Errorf("want %v, got %v", want, got)
	}
	if err := f.d.checkRules(bg); err != nil {
		t.Error(err)
	}
}

func TestUnpaidOrdersAreCancelled(t *testing.T) {
	f := setup(t)
	c, r := f.Customer(), f.Restaurant(f.at)
	old, fresh, paid := f.Order(c, r, "PLACED"), f.Order(c, r, "PLACED"), f.Order(c, r, "PLACED")
	f.Exec(`UPDATE orders SET created_at = now() - interval '16 minutes' WHERE id IN ($1, $2)`, old, paid)
	f.Exec(`UPDATE orders SET paid_at = now() WHERE id = $1`, paid)
	if err := f.d.cancelUnpaid(bg); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{old: "CANCELLED", fresh: "PLACED", paid: "PLACED"} {
		var got string
		if f.Scan(&got, `SELECT status FROM orders WHERE id = $1`, id); got != want {
			t.Errorf("want %s, got %s", want, got)
		}
	}
	if f.count(`order_events WHERE type = 'CANCELLED' AND order_id = $1`, old) != 1 {
		t.Error("the cancellation isn't on the timeline")
	}
}

func TestSilentRiderRaisesOneAlertAndKeepsTheOrder(t *testing.T) {
	f := setup(t)
	rider := f.riderAt(1, 2)
	order := f.readyOrder()
	f.work()
	_, offer := f.offerFor(order)
	f.d.Accept(bg, rider, offer)
	alerts := func() int {
		var wg sync.WaitGroup
		for range 2 { // two workers
			wg.Go(func() {
				if err := f.d.alertSilentRiders(bg); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return f.count(`order_events WHERE order_id = $1 AND type = 'ALERT_RIDER_SILENT'`, order)
	}
	f.RDB.ZAdd(bg, "riders:seen", redisZ(time.Now().Add(-61*time.Second), rider))
	if n := alerts(); n != 0 {
		t.Errorf("Redis has only just started, so nobody can be called silent: got %d alerts", n)
	}
	f.RDB.Set(bg, "riders:since", time.Now().Add(-2*time.Minute).UnixMilli(), 0)
	if n := alerts(); n != 1 {
		t.Errorf("want 1 alert, got %d", n)
	}
	if n := alerts(); n != 1 {
		t.Errorf("the alert was repeated: %d", n)
	}
	if r, _ := f.offerFor(order); r != rider {
		t.Error("the order must stay with its rider until an admin releases it")
	}
}

// The central race: a rider accepts at the very moment the offer runs out.
func TestAcceptAgainstExpiry(t *testing.T) {
	f := setup(t)
	accepted := 0
	for range 60 {
		rider := f.riderAt(1, 1)
		order := f.readyOrder()
		f.work()
		_, offer := f.offerFor(order)
		f.Exec(`UPDATE offers SET expires_at = clock_timestamp() + interval '20 milliseconds' WHERE id = $1`, offer)

		var wg sync.WaitGroup
		var acceptErr error
		wg.Go(func() {
			time.Sleep(10*time.Millisecond + rand.N(15*time.Millisecond))
			_, acceptErr = f.d.Accept(bg, rider, offer)
		})
		for range 2 {
			wg.Go(func() {
				time.Sleep(15*time.Millisecond + rand.N(10*time.Millisecond))
				if _, err := f.d.expireNext(bg); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		var status string
		f.Scan(&status, `SELECT status FROM offers WHERE id = $1`, offer)
		if (acceptErr == nil) != (status == "ACCEPTED") {
			t.Fatalf("the rider was told %v but the offer is %s", acceptErr, status)
		}
		if acceptErr == nil {
			accepted++
		} else if !isConflict(acceptErr) {
			t.Fatal(acceptErr)
		}
		f.checkRules()
		f.RDB.FlushDB(bg) // take this rider offline, and clear the line, for the next round
		f.Exec(`DELETE FROM dispatch_jobs`)
		f.Exec(`UPDATE orders SET status = 'CANCELLED' WHERE id = $1`, order)
		f.Exec(`UPDATE offers SET status = 'CANCELLED' WHERE order_id = $1 AND status IN ('PENDING', 'ACCEPTED')`, order)
		f.Exec(`UPDATE riders SET slots_in_use = 0`)
	}
	t.Logf("the rider won %d of 60 races", accepted)
	if accepted == 0 || accepted == 60 {
		t.Error("one side always won, so this test never raced anything")
	}
}

func TestAcceptAgainstCancel(t *testing.T) {
	f := setup(t)
	accepted := 0
	for range 40 {
		rider := f.riderAt(1, 1)
		order := f.readyOrder()
		f.work()
		_, offer := f.offerFor(order)
		var wg sync.WaitGroup
		wg.Go(func() {
			time.Sleep(rand.N(4 * time.Millisecond))
			if _, err := f.d.Accept(bg, rider, offer); err == nil {
				accepted++
			} else if !isConflict(err) {
				t.Error(err)
			}
		})
		wg.Go(func() {
			time.Sleep(rand.N(8 * time.Millisecond))
			err := db.InTx(bg, f.Pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(bg, `SELECT FROM orders WHERE id = $1 FOR UPDATE`, order); err != nil {
					return err
				}
				if _, err := tx.Exec(bg, `UPDATE orders SET status = 'CANCELLED' WHERE id = $1`, order); err != nil {
					return err
				}
				return CancelForOrder(bg, tx, order)
			})
			if err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		if r, _ := f.offerFor(order); r != "" {
			t.Fatal("a cancelled order still has a live offer")
		}
		f.checkRules()
		f.RDB.FlushDB(bg)
	}
	t.Logf("the accept came first in %d of 40 races", accepted)
	if accepted == 0 || accepted == 40 {
		t.Error("one side always won, so this test never raced anything")
	}
}

// Many workers and too few riders: 60 orders for 20 places. Riders accept,
// ignore and deliver at random until every order is delivered.
func TestManyWorkersFewRiders(t *testing.T) {
	f := setup(t)
	f.d.cfg.OfferTTL = 150 * time.Millisecond
	const orders = 60
	var riders []string
	for i := range 10 {
		riders = append(riders, f.riderAt(0.2*float64(i), 2))
	}
	for range orders {
		f.readyOrder()
	}
	ctx, stop := context.WithTimeout(bg, 40*time.Second)
	defer stop()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { f.d.Run(ctx) })
	}
	for _, rider := range riders {
		wg.Go(func() {
			for ctx.Err() == nil {
				time.Sleep(rand.N(40 * time.Millisecond))
				var offer string
				f.Pool.QueryRow(ctx, `SELECT COALESCE((SELECT id::text FROM offers WHERE rider_id = $1 AND status = 'PENDING' LIMIT 1), '')`, rider).Scan(&offer)
				if offer == "" || rand.IntN(5) == 0 {
					continue
				}
				order, err := f.d.Accept(ctx, rider, offer)
				if err != nil {
					if !isConflict(err) && ctx.Err() == nil {
						t.Error(err)
					}
					continue // too late, which is fine
				}
				time.Sleep(rand.N(30 * time.Millisecond))
				err = db.InTx(ctx, f.Pool, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, `UPDATE orders SET status = 'DELIVERED' WHERE id = $1 AND rider_id = $2`, order, rider); err != nil {
						return err
					}
					return FinishDelivery(ctx, tx, rider)
				})
				if err == nil {
					err = WakeWaiting(ctx, f.Pool)
				}
				if err != nil && ctx.Err() == nil {
					t.Error(err)
				}
			}
		})
	}
	done := func() int { return f.count(`orders WHERE status = 'DELIVERED'`) }
	for ctx.Err() == nil && done() < orders {
		f.checkRules()
		time.Sleep(50 * time.Millisecond)
	}
	delivered := done()
	stop()
	wg.Wait()
	if delivered != orders {
		t.Errorf("delivered %d of %d orders", delivered, orders)
	}
	f.checkRules()
}

// A worker dies in the middle of a job. Its lock and changes vanish with its
// connection, and another worker does the job.
func TestKilledWorkerLosesNothing(t *testing.T) {
	f := setup(t)
	rider := f.riderAt(1, 1)
	order := f.readyOrder()
	conn, err := pgx.ConnectConfig(bg, f.Pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := conn.Begin(bg)
	tx.Exec(bg, `SELECT FROM orders WHERE id = $1 FOR UPDATE`, order)
	if got, err := takeRider(bg, tx, order, []string{rider}); err != nil || got != rider {
		t.Fatal(got, err)
	}
	f.work()
	if r, _ := f.offerFor(order); r != "" {
		t.Fatal("two workers took the same order")
	}
	f.Exec(`SELECT pg_terminate_backend($1)`, int32(conn.PgConn().PID()))
	deadline := time.Now().Add(5 * time.Second)
	for r := ""; r != rider; r, _ = f.offerFor(order) {
		if time.Now().After(deadline) {
			t.Fatal("nobody took over")
		}
		f.work()
		time.Sleep(10 * time.Millisecond)
	}
	f.checkRules()
}

func TestSleepingWorkerIsWokenAtOnce(t *testing.T) {
	f := setup(t)
	f.riderAt(1, 1)
	ctx, stop := context.WithCancel(bg)
	var wg sync.WaitGroup
	wg.Go(func() { f.d.Run(ctx) })
	defer wg.Wait()
	defer stop()
	time.Sleep(500 * time.Millisecond) // asleep for up to 5 seconds now
	order := f.readyOrder()
	start := time.Now()
	for r := ""; r == ""; r, _ = f.offerFor(order) {
		if time.Since(start) > time.Second {
			t.Fatal("no offer within 1 second")
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Logf("offered after %v", time.Since(start))
}

// The rider's request arrives in time but has to wait for a lock, and the offer
// runs out meanwhile. The clock must be read after the wait, not before it.
func TestAcceptThatWaitedTooLongIsLate(t *testing.T) {
	f := setup(t)
	rider := f.riderAt(1, 1)
	order := f.readyOrder()
	f.work()
	_, offer := f.offerFor(order)
	f.Exec(`UPDATE offers SET expires_at = clock_timestamp() + interval '300 milliseconds' WHERE id = $1`, offer)

	tx, err := f.Pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	tx.Exec(bg, `SELECT FROM orders WHERE id = $1 FOR UPDATE`, order)
	result := make(chan error)
	go func() { _, err := f.d.Accept(bg, rider, offer); result <- err }()
	time.Sleep(600 * time.Millisecond)
	tx.Rollback(bg)
	if err := <-result; !isConflict(err) {
		t.Errorf("want 409, got %v", err)
	}
	f.checkRules()
}

// A frozen worker keeps its connection open, and with it a lock on a rider that
// the other workers need. Postgres must end it, or dispatch stops for everyone.
func TestFrozenWorkerDoesNotStopTheOthers(t *testing.T) {
	f := setup(t)
	var timeout string
	if f.Scan(&timeout, `SHOW idle_in_transaction_session_timeout`); timeout != "10s" {
		t.Fatalf("connections must not hold locks forever: %s", timeout)
	}
	rider := f.riderAt(1, 2)
	frozenOrder, order := f.readyOrder(), f.readyOrder()
	conn, err := pgx.ConnectConfig(bg, f.Pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(bg)
	conn.Exec(bg, `SET idle_in_transaction_session_timeout = '1s'`) // so the test needn't take 10
	tx, _ := conn.Begin(bg)
	tx.Exec(bg, `SELECT FROM orders WHERE id = $1 FOR UPDATE`, frozenOrder)
	if _, err := takeRider(bg, tx, frozenOrder, []string{rider}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	f.work() // waits for the rider's lock, then goes on
	if r, _ := f.offerFor(order); r != rider {
		t.Error("the other worker is stuck")
	}
	t.Logf("recovered after %v", time.Since(start))
	f.work()
	if r, _ := f.offerFor(frozenOrder); r != rider {
		t.Error("the frozen worker's order was lost")
	}
	f.checkRules()
}

// 150 orders far from any rider, woken again and again, stand in front of one
// order with a rider next to it. That one must still get its turn.
func TestBackOfTheLineGetsATurn(t *testing.T) {
	f := setup(t)
	rider := f.riderAt(1, 1)
	far := f.Restaurant(eta.Point{Lat: f.at.Lat, Lng: f.at.Lng + 1})
	customer := f.Customer()
	f.Exec(`
		WITH far AS (
			INSERT INTO orders (customer_id, restaurant_id, status, items, total, dropoff_lat, dropoff_lng, request_hash, paid_at, ready_at)
			SELECT $1, $2, 'READY', '[]', 1, 10, 77, '', now(), now() FROM generate_series(1, 150) RETURNING id, ready_at)
		INSERT INTO dispatch_jobs SELECT id, ready_at, now() FROM far`, customer, far)
	order := f.readyOrder()

	ctx, stop := context.WithCancel(bg)
	defer stop()
	go f.d.Run(ctx)
	start := time.Now()
	for r := ""; r != rider; r, _ = f.offerFor(order) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("the order at the back was never tried")
		}
		WakeWaiting(bg, f.Pool) // as if slots kept being freed
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("offered after %v", time.Since(start))
}

// An offer that can't be ended (its rider's slot count is broken) must not keep
// other orders from being matched.
func TestBrokenOfferDoesNotStopMatching(t *testing.T) {
	f := setup(t)
	a := f.riderAt(1, 1)
	broken := f.readyOrder()
	f.work()
	_, offer := f.offerFor(broken)
	f.expire(offer)
	f.Exec(`UPDATE riders SET slots_in_use = 0 WHERE id = $1`, a)
	order := f.readyOrder()
	if err := f.d.doDueWork(bg); err == nil {
		t.Error("the problem must be reported")
	}
	if r, _ := f.offerFor(order); r == "" {
		t.Error("matching stopped")
	}
}
