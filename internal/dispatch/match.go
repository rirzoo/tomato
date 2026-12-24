package dispatch

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/config"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/events"
	"github.com/rirzoo/tomato/internal/live"
	"github.com/rirzoo/tomato/internal/locations"
	"github.com/rirzoo/tomato/internal/metrics"
)

// retryAfter is how long an order waits when no rider could take it. A freed
// slot makes it due sooner, through WakeWaiting.
const retryAfter = 5 * time.Second

type Dispatcher struct {
	pool  *pgxpool.Pool
	rdb   *redis.Client
	store *locations.Store
	cfg   config.Config
}

func New(pool *pgxpool.Pool, rdb *redis.Client, store *locations.Store, cfg config.Config) *Dispatcher {
	return &Dispatcher{pool: pool, rdb: rdb, store: store, cfg: cfg}
}

// matchNext takes the order that has waited longest and offers it to a rider.
// It returns false when no order is left that was due when this pass started.
//
// It searches first, without locks, because that part asks Redis. The decision
// is a separate short transaction that checks everything again. If the search
// was out of date, the worst result is one wasted try.
func (d *Dispatcher) matchNext(ctx context.Context, passStart time.Time) (bool, error) {
	var taken []string // orders that another worker is busy with
	for {
		// With every rider full, searching for each waiting order would be
		// wasted work: hundreds can be waiting at peak. Put them all off at once.
		free, err := d.someoneHasRoom(ctx)
		if err != nil {
			return false, err
		}
		if !free {
			return false, d.putOffAll(ctx)
		}
		var orderID string
		var restaurant eta.Point
		var waited float64
		err = d.pool.QueryRow(ctx, `
			SELECT o.id::text, r.lat, r.lng, extract(epoch FROM clock_timestamp() - j.waiting_since)::float8
			FROM dispatch_jobs j
			JOIN orders o ON o.id = j.order_id
			JOIN restaurants r ON r.id = o.restaurant_id
			WHERE j.next_try_at <= $1 AND j.order_id <> ALL(COALESCE($2::uuid[], '{}'))
			ORDER BY j.waiting_since, j.order_id
			LIMIT 1`, passStart, taken).Scan(&orderID, &restaurant.Lat, &restaurant.Lng, &waited)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		near, err := d.store.Nearest(ctx, d.pool, restaurant, d.radius(waited))
		if err != nil {
			return false, err
		}
		riders := make([]string, len(near)) // closest first
		for i, n := range near {
			riders[i] = n.RiderID
		}
		mine, err := d.decide(ctx, orderID, riders, passStart)
		if err != nil {
			// One broken order must not block everyone behind it.
			slog.Error("could not match order", "order", orderID, "error", err)
			_, err = d.pool.Exec(ctx, `UPDATE dispatch_jobs SET next_try_at = clock_timestamp() + $2 WHERE order_id = $1`,
				orderID, retryAfter)
			return true, err
		}
		if mine {
			return true, nil
		}
		taken = append(taken, orderID)
	}
}

// decide locks the order, checks that it still needs a rider, and offers it to
// the best of these riders. It returns false if another worker has the order.
func (d *Dispatcher) decide(ctx context.Context, orderID string, riders []string, passStart time.Time) (mine bool, err error) {
	var waited float64
	offered, firstTry := false, false
	err = db.InTx(ctx, d.pool, func(tx pgx.Tx) error {
		// SKIP LOCKED: don't wait for a worker that already has this order.
		tag, err := tx.Exec(ctx, `SELECT FROM orders WHERE id = $1 FOR UPDATE SKIP LOCKED`, orderID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		mine = true

		// Read the job now that we hold the lock: another worker may have
		// finished it just before we got here.
		err = tx.QueryRow(ctx, `
			SELECT extract(epoch FROM clock_timestamp() - waiting_since)::float8,
			       NOT EXISTS (SELECT FROM offers WHERE order_id = $1)
			FROM dispatch_jobs WHERE order_id = $1 AND next_try_at <= $2
			FOR UPDATE`, orderID, passStart).Scan(&waited, &firstTry)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		riderID, err := takeRider(ctx, tx, orderID, riders)
		if err != nil {
			return err
		}
		if riderID == "" {
			return noRider(ctx, tx, orderID)
		}
		offered = true
		return d.makeOffer(ctx, tx, orderID, riderID)
	})
	if err == nil && offered {
		metrics.Offers.WithLabelValues("made").Inc()
		if firstTry {
			metrics.ReadyToOffer.Observe(waited)
		}
	}
	return mine, err
}

// radius grows while an order waits, up to a limit.
func (d *Dispatcher) radius(waitedSeconds float64) float64 {
	steps := int(waitedSeconds / d.cfg.RadiusEvery.Seconds())
	return min(d.cfg.RadiusStartKm+float64(steps)*d.cfg.RadiusStepKm, d.cfg.RadiusMaxKm)
}

// takeRider picks the best of these riders, given closest first, and reserves
// one of their slots. Riders who already let this order expire come last.
// Riders an admin released from this order are never picked again.
func takeRider(ctx context.Context, tx pgx.Tx, orderID string, riders []string) (string, error) {
	for {
		var riderID string
		err := tx.QueryRow(ctx, `
			SELECT r.id::text
			FROM unnest($2::uuid[]) WITH ORDINALITY AS near (id, place)
			JOIN riders r ON r.id = near.id
			LEFT JOIN offers past ON past.order_id = $1 AND past.rider_id = r.id
			WHERE r.slots_in_use < r.capacity
			GROUP BY r.id, near.place
			HAVING count(*) FILTER (WHERE past.status = 'RELEASED') = 0
			ORDER BY count(*) FILTER (WHERE past.status = 'EXPIRED'), near.place
			LIMIT 1`, orderID, riders).Scan(&riderID)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		// Check and reserve in one statement. If another worker just took the
		// last slot, no row changes and we look for the next best rider.
		tag, err := tx.Exec(ctx, `
			UPDATE riders SET slots_in_use = slots_in_use + 1
			WHERE id = $1 AND slots_in_use < capacity`, riderID)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() == 1 {
			return riderID, nil
		}
	}
}

func (d *Dispatcher) makeOffer(ctx context.Context, tx pgx.Tx, orderID, riderID string) error {
	var offerID string
	err := tx.QueryRow(ctx, `
		INSERT INTO offers (order_id, rider_id, offered_at, expires_at)
		SELECT $1, $2, t, t + $3 FROM clock_timestamp() AS t
		RETURNING id::text`, orderID, riderID, d.cfg.OfferTTL).Scan(&offerID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM dispatch_jobs WHERE order_id = $1`, orderID); err != nil {
		return err
	}
	return events.Add(ctx, tx, events.Event{OrderID: orderID, Type: events.Offered, RiderID: riderID,
		Details: map[string]any{"offer_id": offerID}})
}

// noRider keeps the order's place in line and tries again soon. The event is
// saved once per wait, not at every try.
func noRider(ctx context.Context, tx pgx.Tx, orderID string) error {
	_, err := tx.Exec(ctx, `UPDATE dispatch_jobs SET next_try_at = clock_timestamp() + $2 WHERE order_id = $1`,
		orderID, retryAfter)
	if err != nil {
		return err
	}
	var last string
	err = tx.QueryRow(ctx, `SELECT type FROM order_events WHERE order_id = $1 ORDER BY id DESC LIMIT 1`, orderID).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if last == events.NoRiderNearby {
		return nil
	}
	return events.Add(ctx, tx, events.Event{OrderID: orderID, Type: events.NoRiderNearby})
}

func (d *Dispatcher) someoneHasRoom(ctx context.Context) (bool, error) {
	online, err := d.store.Online(ctx, d.pool)
	if err != nil {
		return false, err
	}
	ids := make([]string, 0, len(online))
	for id := range online {
		ids = append(ids, id)
	}
	var free bool
	err = d.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM riders WHERE id = ANY($1::uuid[]) AND slots_in_use < capacity)`, ids).Scan(&free)
	return free, err
}

func (d *Dispatcher) putOffAll(ctx context.Context) error {
	tag, err := d.pool.Exec(ctx, `
		UPDATE dispatch_jobs SET next_try_at = clock_timestamp() + $1
		WHERE order_id IN (
			SELECT order_id FROM dispatch_jobs WHERE next_try_at <= clock_timestamp()
			ORDER BY order_id FOR UPDATE SKIP LOCKED)`, retryAfter)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	// A slot may have been freed between our check and the update above, which
	// would undo its wake-up. Checking once more closes that gap.
	free, err := d.someoneHasRoom(ctx)
	if err != nil || !free {
		return err
	}
	return WakeWaiting(ctx, d.pool)
}

// expireNext ends one offer whose time is up and puts its order back in line,
// at its old place. It returns false when no offer is overdue.
//
// The result says whether to look for more; expired says whether this call
// really ended an offer, or found that someone else had just dealt with it.
func (d *Dispatcher) expireNext(ctx context.Context) (bool, error) {
	var orderID string
	found, expired := false, false
	err := db.InTx(ctx, d.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT o.id::text FROM offers f JOIN orders o ON o.id = f.order_id
			WHERE f.status = 'PENDING' AND f.expires_at <= clock_timestamp()
			ORDER BY f.expires_at LIMIT 1
			FOR UPDATE OF o SKIP LOCKED`).Scan(&orderID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true

		// Check again under the lock: the rider may have accepted in time, just
		// before we got it.
		var overdue bool
		err = tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM offers
			WHERE order_id = $1 AND status = 'PENDING' AND expires_at <= clock_timestamp())`, orderID).Scan(&overdue)
		if err != nil || !overdue {
			return err
		}
		riderID, err := endLiveOffer(ctx, tx, orderID, "EXPIRED")
		if err != nil {
			return err
		}
		if err := events.Add(ctx, tx, events.Event{OrderID: orderID, Type: events.OfferExpired, RiderID: riderID}); err != nil {
			return err
		}
		expired = true
		return Enqueue(ctx, tx, orderID)
	})
	if err != nil || !expired {
		return found && err == nil, err
	}
	metrics.Offers.WithLabelValues("expired").Inc()
	live.OrderChanged(ctx, d.rdb, orderID)
	return true, WakeWaiting(ctx, d.pool) // the rider's slot is free for other orders too
}
