package dispatch

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/events"
	"github.com/rirzoo/tomato/internal/live"
	"github.com/rirzoo/tomato/internal/metrics"
)

// checkEvery is the longest a worker sleeps. It is the backup for a lost
// wake-up, and how often the slower checks run.
const checkEvery = 5 * time.Second

// rulesEvery is how often a worker looks for broken rules.
const rulesEvery = 30 * time.Second

// Run is the worker: do all the work that is due, then sleep until something
// is due, Postgres wakes us, or 5 seconds pass. Several workers can run at once.
func (d *Dispatcher) Run(ctx context.Context) {
	wake := make(chan struct{}, 1)
	go d.listen(ctx, wake)
	// These run beside the matching, so a long line can't hold them up.
	go regularly(ctx, checkEvery, d.sweep)
	go regularly(ctx, rulesEvery, d.checkRules)

	for ctx.Err() == nil {
		err := d.doDueWork(ctx)
		var wait time.Duration
		if err == nil {
			wait, err = d.untilNextDue(ctx)
		}
		if err != nil {
			wait = time.Second // Postgres may be down: don't hammer it
			if ctx.Err() == nil {
				slog.Error("dispatch worker", "error", err)
			}
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-time.After(wait):
		}
	}
}

// doDueWork ends overdue offers and matches waiting orders until nothing is due.
//
// It goes through the line in passes. A pass covers the orders that were due
// when it started, longest wait first. Orders woken in the meantime join the
// next pass. Without this, frequent wake-ups would restart the line again and
// again, and the orders at the back would never get a turn.
func (d *Dispatcher) doDueWork(ctx context.Context) error {
	var expireErr error
	for {
		var passStart time.Time
		if err := d.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&passStart); err != nil {
			return err
		}
		busy := false
		for {
			// Expiry goes first, because it can free the slot an order needs. If
			// it fails, matching must still go on, so try expiry again later.
			if expireErr == nil {
				var expired bool
				expired, expireErr = limited(ctx, d.expireNext)
				if expired {
					busy = true
					continue
				}
			}
			matched, err := limited(ctx, func(ctx context.Context) (bool, error) { return d.matchNext(ctx, passStart) })
			if err != nil {
				return err
			}
			if !matched {
				break
			}
			busy = true
		}
		if !busy {
			return expireErr
		}
	}
}

// limited gives one step 15 seconds, so a dead connection can't hang a worker.
func limited(ctx context.Context, step func(context.Context) (bool, error)) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return step(ctx)
}

// untilNextDue is the time to the next offer expiry or retry, at most 5 seconds.
func (d *Dispatcher) untilNextDue(ctx context.Context) (time.Duration, error) {
	var seconds *float64
	err := d.pool.QueryRow(ctx, `
		SELECT extract(epoch FROM least(
			(SELECT min(expires_at) FROM offers WHERE status = 'PENDING'),
			(SELECT min(next_try_at) FROM dispatch_jobs)) - clock_timestamp())::float8`).Scan(&seconds)
	if err != nil || seconds == nil {
		return checkEvery, err
	}
	// Never below 50 ms: due work may be in another worker's hands already.
	wait := time.Duration(*seconds * float64(time.Second))
	return min(max(wait, 50*time.Millisecond), checkEvery), nil
}

// listen passes wake-ups from Postgres (LISTEN/NOTIFY) to the worker. It keeps
// its own connection, and reconnects if that is lost.
func (d *Dispatcher) listen(ctx context.Context, wake chan<- struct{}) {
	for ctx.Err() == nil {
		err := func() error {
			conn, err := pgx.ConnectConfig(ctx, d.pool.Config().ConnConfig)
			if err != nil {
				return err
			}
			defer conn.Close(context.Background())
			if _, err := conn.Exec(ctx, "LISTEN "+wakeChannel); err != nil {
				return err
			}
			for {
				if _, err := conn.WaitForNotification(ctx); err != nil {
					return err
				}
				select {
				case wake <- struct{}{}:
				default: // a wake-up is already waiting; one is enough
				}
			}
		}()
		if ctx.Err() == nil {
			slog.Warn("wake-ups lost, reconnecting", "error", err)
			time.Sleep(time.Second)
		}
	}
}

func regularly(ctx context.Context, every time.Duration, check func(context.Context) error) {
	for ctx.Err() == nil {
		if err := check(ctx); err != nil && ctx.Err() == nil {
			slog.Error("dispatch checks", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(every):
		}
	}
}

// sweep cancels unpaid orders and looks for silent riders.
func (d *Dispatcher) sweep(ctx context.Context) error {
	if err := d.cancelUnpaid(ctx); err != nil {
		return err
	}
	if err := d.alertSilentRiders(ctx); err != nil {
		return err
	}
	var waiting int
	err := d.pool.QueryRow(ctx, `SELECT count(*) FROM dispatch_jobs`).Scan(&waiting)
	metrics.WaitingOrders.Set(float64(waiting))
	return err
}

// cancelUnpaid cancels orders that weren't paid in time. If the payment commits
// first, Postgres re-checks the conditions and leaves the order alone.
func (d *Dispatcher) cancelUnpaid(ctx context.Context) error {
	rows, err := d.pool.Query(ctx, `
		WITH overdue AS (
			SELECT id FROM orders
			WHERE status = 'PLACED' AND paid_at IS NULL AND created_at <= clock_timestamp() - $1::interval
			ORDER BY created_at LIMIT 500
			FOR UPDATE SKIP LOCKED
		), cancelled AS (
			UPDATE orders SET status = 'CANCELLED' WHERE id IN (SELECT id FROM overdue) RETURNING id
		)
		INSERT INTO order_events (order_id, type, details)
		SELECT id, $2, '{"reason": "not paid in time"}' FROM cancelled
		RETURNING order_id::text`, d.cfg.UnpaidTTL, events.Cancelled)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if len(ids) > 0 {
		live.OrderChanged(ctx, d.rdb, ids...)
	}
	return err
}

// alertSilentRiders tells operations about riders who hold an order but have
// stopped sending their location: once per assignment, and never reassigning
// by itself, because the rider may still be on the way.
func (d *Dispatcher) alertSilentRiders(ctx context.Context) error {
	rows, err := d.pool.Query(ctx, `
		SELECT o.id::text, f.id::text, f.rider_id::text
		FROM orders o JOIN offers f ON f.order_id = o.id AND f.status = 'ACCEPTED'
		WHERE o.status IN ('READY', 'PICKED_UP') AND o.rider_id IS NOT NULL
		  AND NOT EXISTS (SELECT FROM order_events e WHERE e.order_id = o.id
		                  AND e.type = $1 AND e.details->>'offer_id' = f.id::text)`, events.AlertSilent)
	if err != nil {
		return err
	}
	type assignment struct{ OrderID, OfferID, RiderID string }
	active, err := pgx.CollectRows(rows, pgx.RowToStructByPos[assignment])
	if err != nil {
		return err
	}
	riderIDs := make([]string, len(active))
	for i, a := range active {
		riderIDs[i] = a.RiderID
	}
	silent, err := d.store.Silent(ctx, d.pool, riderIDs...)
	if err != nil {
		return nil // Redis is down or just back, so we can't tell. Checked again in 5 seconds
	}
	isSilent := map[string]bool{}
	for _, id := range silent {
		isSilent[id] = true
	}
	for _, a := range active {
		if !isSilent[a.RiderID] {
			continue
		}
		err := db.InTx(ctx, d.pool, func(tx pgx.Tx) error {
			// The order lock makes the other worker wait, and then see our alert.
			if _, err := tx.Exec(ctx, `SELECT FROM orders WHERE id = $1 FOR UPDATE`, a.OrderID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO order_events (order_id, type, rider_id, details)
				SELECT o.id, $2, f.rider_id, jsonb_build_object('offer_id', f.id, 'order_status', o.status)
				FROM orders o JOIN offers f ON f.order_id = o.id
				WHERE f.id = $1 AND f.status = 'ACCEPTED' AND o.status IN ('READY', 'PICKED_UP')
				  AND NOT EXISTS (SELECT FROM order_events e WHERE e.order_id = o.id
				                  AND e.type = $2 AND e.details->>'offer_id' = f.id::text)`,
				a.OfferID, events.AlertSilent)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}
