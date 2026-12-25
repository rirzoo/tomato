// Package progress reads where an order is right now and when it should arrive.
// Tracking, payments and AI support all use it, so they can never disagree.
package progress

import (
	"context"
	"time"

	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/locations"
)

// lateAfter is how far past the promise an order must be to count as late.
// ETAs move by a few seconds all the time, and that isn't worth an alarm.
const lateAfter = time.Minute

type Progress struct {
	OrderID      string
	CustomerID   string
	RestaurantID string
	RiderID      string // empty until a rider accepts
	Status       string
	Rider        *locations.Position // nil if there is no rider or no known position
	PromisedAt   *time.Time          // the first ETA, saved at payment
	ETA          *time.Time          // nil once delivered or cancelled
	Late         bool                // the ETA, or the actual delivery, is over a minute past PromisedAt
}

// Read returns pgx.ErrNoRows if the order doesn't exist.
func Read(ctx context.Context, q db.Querier, store *locations.Store, orderID string) (Progress, error) {
	p := Progress{OrderID: orderID}
	var f eta.Facts
	var deliveredAt *time.Time
	var offered bool
	err := q.QueryRow(ctx, `
		SELECT o.customer_id::text, o.restaurant_id::text, COALESCE(o.rider_id::text, ''), o.status,
		       o.paid_at, o.promised_at, o.dropoff_lat, o.dropoff_lng, r.lat, r.lng, r.prep_minutes,
		       (SELECT count(*) FROM dispatch_jobs j WHERE j.waiting_since < COALESCE(o.ready_at, 'infinity')),
		       (SELECT max(created_at) FROM order_events e WHERE e.order_id = o.id AND e.type = 'DELIVERED'),
		       EXISTS (SELECT FROM offers f WHERE f.order_id = o.id AND f.status = 'PENDING')
		FROM orders o JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.id = $1`, orderID).Scan(
		&p.CustomerID, &p.RestaurantID, &p.RiderID, &p.Status,
		&f.PaidAt, &p.PromisedAt, &f.Dropoff.Lat, &f.Dropoff.Lng, &f.Restaurant.Lat, &f.Restaurant.Lng, &f.PrepMinutes,
		&f.Ahead, &deliveredAt, &offered)
	if err != nil {
		return p, err
	}
	f.Status = p.Status

	switch {
	case p.Status == "DELIVERED" || p.Status == "CANCELLED":
		p.Late = deliveredAt != nil && p.PromisedAt != nil && deliveredAt.Sub(*p.PromisedAt) > lateAfter
		return p, nil
	case p.RiderID != "":
		last, err := store.Last(ctx, q, p.RiderID)
		if err != nil {
			return p, err
		}
		if pos, known := last[p.RiderID]; known {
			p.Rider, f.Rider = &pos, &pos.Point
		} else {
			f.Rider = &f.Restaurant // assigned but position unknown: assume they are at the restaurant
		}
	default:
		online, err := store.Online(ctx, q)
		if err != nil {
			return p, err
		}
		ids := make([]string, 0, len(online))
		for id := range online {
			ids = append(ids, id)
		}
		err = q.QueryRow(ctx, `
			SELECT COALESCE(sum(capacity - slots_in_use), 0), COALESCE(sum(capacity), 0)
			FROM riders WHERE id = ANY($1::uuid[])`, ids).Scan(&f.FreeSlots, &f.TotalSlots)
		if err != nil {
			return p, err
		}
		if offered { // a slot is already held for this order
			f.Ahead, f.FreeSlots = 0, max(1, f.FreeSlots)
		}
	}
	now := time.Now()
	arrival := now.Add(eta.Remaining(f, now)).Truncate(time.Second)
	p.ETA = &arrival
	p.Late = p.PromisedAt != nil && arrival.Sub(*p.PromisedAt) > lateAfter
	return p, nil
}
