// Package dispatch gives each ready order to exactly one rider.
//
// Every transaction here locks rows in the same order: the order, then its
// offer, then the rider. Two transactions can then never wait for each other.
package dispatch

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rirzoo/tomato/internal/db"
)

// wakeChannel is the Postgres channel that wakes sleeping workers.
const wakeChannel = "dispatch"

// The functions below are called by whoever changes an order. The caller must
// already hold the lock on the order row (SELECT ... FOR UPDATE) and passes its
// own transaction, so the order and its dispatch state are saved together.

// Enqueue puts a READY order in the line for a rider. Its place depends on
// ready_at, which never changes, so an order that comes back keeps its place.
// Postgres sends the wake-up only if the transaction commits.
func Enqueue(ctx context.Context, tx pgx.Tx, orderID string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO dispatch_jobs (order_id, waiting_since, next_try_at)
		SELECT id, ready_at, clock_timestamp() FROM orders WHERE id = $1`, orderID)
	if err != nil {
		return err
	}
	return wakeWorkers(ctx, tx)
}

// CancelForOrder takes a cancelled order out of the line, ends its live offer
// and frees the rider's slot. Call WakeWaiting after the commit.
func CancelForOrder(ctx context.Context, tx pgx.Tx, orderID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM dispatch_jobs WHERE order_id = $1`, orderID); err != nil {
		return err
	}
	_, err := endLiveOffer(ctx, tx, orderID, "CANCELLED")
	return err
}

// FinishDelivery frees the slot of the rider who delivered the order.
// Call WakeWaiting after the commit.
func FinishDelivery(ctx context.Context, tx pgx.Tx, riderID string) error {
	return freeSlot(ctx, tx, riderID)
}

// WakeWaiting makes every waiting order due now, because a slot is free. It
// runs in its own short step after the commit and skips rows a worker is
// holding, so it can't block or deadlock. If it is lost, orders are still
// retried within 5 seconds.
func WakeWaiting(ctx context.Context, q db.Querier) error {
	// Other orders depend on this, so do it even if the client has hung up.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := q.Exec(ctx, `
		UPDATE dispatch_jobs SET next_try_at = clock_timestamp()
		WHERE order_id IN (
			SELECT order_id FROM dispatch_jobs WHERE next_try_at > clock_timestamp()
			ORDER BY order_id FOR UPDATE SKIP LOCKED)`)
	if err != nil {
		return err
	}
	return wakeWorkers(ctx, q)
}

func wakeWorkers(ctx context.Context, q db.Querier) error {
	_, err := q.Exec(ctx, `SELECT pg_notify($1, '')`, wakeChannel)
	return err
}

// endLiveOffer closes the order's pending or accepted offer, if it has one,
// and frees that rider's slot. It returns the rider, or "" if there was none.
func endLiveOffer(ctx context.Context, tx pgx.Tx, orderID, status string) (riderID string, err error) {
	err = tx.QueryRow(ctx, `
		UPDATE offers SET status = $2, closed_at = clock_timestamp()
		WHERE order_id = $1 AND status IN ('PENDING', 'ACCEPTED')
		RETURNING rider_id::text`, orderID, status).Scan(&riderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return riderID, freeSlot(ctx, tx, riderID)
}

func freeSlot(ctx context.Context, tx pgx.Tx, riderID string) error {
	_, err := tx.Exec(ctx, `UPDATE riders SET slots_in_use = slots_in_use - 1 WHERE id = $1`, riderID)
	return err
}
