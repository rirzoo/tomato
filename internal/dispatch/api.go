package dispatch

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/events"
	"github.com/rirzoo/tomato/internal/live"
	"github.com/rirzoo/tomato/internal/metrics"
	"github.com/rirzoo/tomato/internal/web"
)

type riderInput struct {
	RiderID string `path:"id" format:"uuid" minLength:"36" maxLength:"36"`
}

type offer struct {
	OfferID string `json:"offer_id"`
	OrderID string `json:"order_id"`
}

type offersOutput struct {
	Body struct {
		Offers []offer `json:"offers"`
	}
}

type acceptInput struct {
	RiderID string `path:"id" format:"uuid" minLength:"36" maxLength:"36"`
	OfferID string `path:"offerId" format:"uuid" minLength:"36" maxLength:"36"`
}

type acceptOutput struct {
	Body struct {
		OfferID string `json:"offer_id"`
		OrderID string `json:"order_id"`
		Status  string `json:"status" example:"ACCEPTED"`
	}
}

type releaseInput struct {
	OrderID string `path:"id" format:"uuid" minLength:"36" maxLength:"36"`
}

type releaseOutput struct {
	Body struct {
		OrderID string `json:"order_id"`
		Status  string `json:"status" example:"READY"`
	}
}

func Register(api huma.API, d *Dispatcher) {
	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "list-offers", Method: http.MethodGet, Path: "/api/riders/{id}/offers",
		Summary: "List a rider's open offers", Tags: []string{"Riders"},
	}, auth.Rider), func(ctx context.Context, in *riderInput) (*offersOutput, error) {
		if err := onlyYourself(ctx, in.RiderID); err != nil {
			return nil, err
		}
		rows, err := d.pool.Query(ctx, `
			SELECT id::text, order_id::text FROM offers
			WHERE rider_id = $1 AND status = 'PENDING' AND expires_at > clock_timestamp()
			ORDER BY offered_at`, in.RiderID)
		if err != nil {
			return nil, err
		}
		out := &offersOutput{}
		out.Body.Offers, err = pgx.CollectRows(rows, pgx.RowToStructByPos[offer])
		return out, err
	})

	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "accept-offer", Method: http.MethodPost, Path: "/api/riders/{id}/offers/{offerId}/accept",
		Summary:     "Accept an offer",
		Description: "Works for 30 seconds after the offer was made; later it returns 409. Accepting again returns the same result.",
		Tags:        []string{"Riders"}, Errors: []int{http.StatusNotFound, http.StatusConflict},
	}, auth.Rider), func(ctx context.Context, in *acceptInput) (*acceptOutput, error) {
		if err := onlyYourself(ctx, in.RiderID); err != nil {
			return nil, err
		}
		orderID, err := d.Accept(ctx, in.RiderID, in.OfferID)
		if err != nil {
			return nil, err
		}
		out := &acceptOutput{}
		out.Body.OfferID, out.Body.OrderID, out.Body.Status = in.OfferID, orderID, "ACCEPTED"
		return out, nil
	})

	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "release-order", Method: http.MethodPost, Path: "/api/orders/{id}/release",
		Summary:     "Take an order back from its rider",
		Description: "For riders who went silent before pickup. The order keeps its place in line and is offered to someone else.",
		Tags:        []string{"Operations"}, Errors: []int{http.StatusNotFound, http.StatusConflict},
	}, auth.Admin), func(ctx context.Context, in *releaseInput) (*releaseOutput, error) {
		if err := d.Release(ctx, in.OrderID, auth.From(ctx).ID); err != nil {
			return nil, err
		}
		out := &releaseOutput{}
		out.Body.OrderID, out.Body.Status = in.OrderID, "READY"
		return out, nil
	})
}

func onlyYourself(ctx context.Context, riderID string) error {
	if auth.From(ctx).ID != riderID {
		return web.Fail(http.StatusForbidden, "not_your_account", "Riders can only see and accept their own offers.")
	}
	return nil
}

// Accept gives the order to the rider, if the offer is still open.
//
// Accept, expiry, cancel and release all lock the order row first, so only one
// of them can act on an offer; the others then see what it did.
func (d *Dispatcher) Accept(ctx context.Context, riderID, offerID string) (orderID string, err error) {
	repeated := false
	err = db.InTx(ctx, d.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT order_id::text FROM offers WHERE id = $1 AND rider_id = $2`,
			offerID, riderID).Scan(&orderID)
		if errors.Is(err, pgx.ErrNoRows) {
			return web.Fail(http.StatusNotFound, "offer_not_found", "You have no such offer.")
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT FROM orders WHERE id = $1 FOR UPDATE`, orderID); err != nil {
			return err
		}

		// Read the offer only now. We may have waited for the lock, so the time
		// must be the real one: now() would give the start of the transaction
		// and let a late accept through.
		var status string
		var inTime bool
		err = tx.QueryRow(ctx, `SELECT status, expires_at > clock_timestamp() FROM offers WHERE id = $1 FOR UPDATE`,
			offerID).Scan(&status, &inTime)
		if err != nil {
			return err
		}
		switch {
		case status == "ACCEPTED":
			repeated = true // same answer as the first time, and nothing changes
			return nil
		case status == "CANCELLED":
			return web.Fail(http.StatusConflict, "offer_cancelled", "This order was cancelled.")
		case status == "RELEASED":
			return web.Fail(http.StatusConflict, "offer_released", "This order was taken back by operations.")
		case status != "PENDING" || !inTime:
			metrics.Offers.WithLabelValues("late_accept").Inc()
			return web.Fail(http.StatusConflict, "offer_expired", "Too late: this offer has expired.")
		}

		// The slot was already reserved when the offer was made.
		if _, err := tx.Exec(ctx, `UPDATE offers SET status = 'ACCEPTED', closed_at = clock_timestamp() WHERE id = $1`, offerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE orders SET rider_id = $2 WHERE id = $1`, orderID, riderID); err != nil {
			return err
		}
		return events.Add(ctx, tx, events.Event{OrderID: orderID, Type: events.RiderAssigned, ActorID: riderID, RiderID: riderID,
			Details: map[string]any{"offer_id": offerID}})
	})
	if err != nil {
		return "", err
	}
	if repeated {
		return orderID, nil
	}
	metrics.Offers.WithLabelValues("accepted").Inc()
	live.OrderChanged(ctx, d.rdb, orderID)
	return orderID, nil
}

// Release takes an accepted order back from a rider who hasn't picked it up.
func (d *Dispatcher) Release(ctx context.Context, orderID, adminID string) error {
	err := db.InTx(ctx, d.pool, func(tx pgx.Tx) error {
		var status string
		var assigned bool
		err := tx.QueryRow(ctx, `SELECT status, rider_id IS NOT NULL FROM orders WHERE id = $1 FOR UPDATE`,
			orderID).Scan(&status, &assigned)
		if errors.Is(err, pgx.ErrNoRows) {
			return web.Fail(http.StatusNotFound, "order_not_found", "There is no such order.")
		}
		if err != nil {
			return err
		}
		if status != "READY" || !assigned {
			return web.Fail(http.StatusConflict, "not_releasable", "Only an order with a rider who hasn't picked it up can be released.")
		}
		riderID, err := endLiveOffer(ctx, tx, orderID, "RELEASED")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE orders SET rider_id = NULL WHERE id = $1`, orderID); err != nil {
			return err
		}
		if err := events.Add(ctx, tx, events.Event{OrderID: orderID, Type: events.RiderReleased, ActorID: adminID, RiderID: riderID}); err != nil {
			return err
		}
		return Enqueue(ctx, tx, orderID)
	})
	if err != nil {
		return err
	}
	metrics.Offers.WithLabelValues("released").Inc()
	live.OrderChanged(ctx, d.rdb, orderID)
	if err := WakeWaiting(ctx, d.pool); err != nil {
		slog.Warn("could not wake waiting orders", "error", err) // they are retried within 5 seconds
	}
	return nil
}
