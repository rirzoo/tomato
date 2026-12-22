// Package events writes the timeline of each order.
package events

import (
	"context"

	"github.com/rirzoo/tomato/internal/db"
)

const (
	Placed        = "PLACED"
	Paid          = "PAID"
	Accepted      = "ACCEPTED"
	Ready         = "READY"
	Offered       = "OFFERED"
	OfferExpired  = "OFFER_EXPIRED"
	RiderAssigned = "RIDER_ASSIGNED"
	RiderReleased = "RIDER_RELEASED"
	NoRiderNearby = "NO_RIDER_NEARBY"
	PickedUp      = "PICKED_UP"
	Delivered     = "DELIVERED"
	Cancelled     = "CANCELLED"
	AlertRefund   = "ALERT_REFUND"  // money may need to go back to the customer
	AlertPayment  = "ALERT_PAYMENT" // a payment didn't match its order
	AlertSilent   = "ALERT_RIDER_SILENT"
)

type Event struct {
	OrderID string
	Type    string
	ActorID string         // empty: the system did it
	RiderID string         // empty: no rider involved
	Details map[string]any // may be nil
}

// Add saves an event. Pass the transaction that makes the change, so the
// timeline and the change are saved together or not at all.
func Add(ctx context.Context, tx db.Querier, e Event) error {
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO order_events (order_id, type, actor_id, rider_id, details)
		VALUES ($1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, $5)`,
		e.OrderID, e.Type, e.ActorID, e.RiderID, e.Details)
	return err
}
