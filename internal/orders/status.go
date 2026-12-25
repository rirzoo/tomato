package orders

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/dispatch"
	"github.com/rirzoo/tomato/internal/events"
	"github.com/rirzoo/tomato/internal/live"
	"github.com/rirzoo/tomato/internal/web"
)

// moves holds every allowed move: new status -> who may ask -> from which statuses.
var moves = map[string]map[string][]string{
	accepted:  {auth.Restaurant: {placed}},
	ready:     {auth.Restaurant: {accepted}},
	pickedUp:  {auth.Rider: {ready}},
	delivered: {auth.Rider: {pickedUp}},
	cancelled: {
		auth.Customer:   {placed},
		auth.Restaurant: {placed, accepted},
		auth.Admin:      {placed, accepted, ready},
	},
}

type statusInput struct {
	ID   string `path:"id" format:"uuid" minLength:"36" maxLength:"36"`
	Body struct {
		Status string `json:"status" enum:"ACCEPTED,READY,PICKED_UP,DELIVERED,CANCELLED" example:"ACCEPTED"`
		Reason string `json:"reason,omitempty" maxLength:"200" doc:"Why it is cancelled. Ignored for other statuses"`
	}
}

// checkMove returns nil if this user may move this order to the new status.
func checkMove(u auth.User, o Order, to string) error {
	from, roleAllowed := moves[to][u.Role]
	if !roleAllowed || !involved(u, o) {
		return web.Fail(http.StatusForbidden, "not_allowed", "You can't set this order to "+to+".")
	}
	if !slices.Contains(from, o.Status) {
		return web.Fail(http.StatusConflict, "illegal_move", "The order is "+o.Status+", so it can't become "+to+".")
	}
	if u.Role == auth.Restaurant && o.PaidAt == nil {
		return web.Fail(http.StatusConflict, "not_paid", "The order isn't paid yet.")
	}
	return nil
}

func changeStatus(ctx context.Context, pool *pgxpool.Pool, rdb *redis.Client, in *statusInput) (*orderOutput, error) {
	user, to := auth.From(ctx), in.Body.Status
	out := &orderOutput{Status: http.StatusOK}
	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		o, err := load(ctx, tx, in.ID, "FOR UPDATE")
		if err != nil {
			return err
		}
		if err := checkMove(user, o, to); err != nil {
			return err
		}
		if to == cancelled {
			err = Cancel(ctx, tx, o.ID, user.ID, in.Body.Reason, o.PaidAt != nil, o.Total)
		} else {
			err = advance(ctx, tx, o, user, to)
		}
		if err != nil {
			return err
		}
		out.Body, err = load(ctx, tx, o.ID, "")
		return err
	})
	if err != nil {
		return nil, err
	}

	live.OrderChanged(ctx, rdb, out.Body.ID)
	if to == delivered || to == cancelled {
		// A slot may be free now. The change is already saved, so a failure
		// here only means that waiting orders are retried a little later.
		if err := dispatch.WakeWaiting(ctx, pool); err != nil {
			slog.Warn("could not wake waiting orders", "error", err)
		}
	}
	return out, nil
}

// advance moves the order one step forward. The caller holds its lock.
func advance(ctx context.Context, tx pgx.Tx, o Order, user auth.User, to string) error {
	_, err := tx.Exec(ctx, `
		UPDATE orders SET status = $2::text, ready_at = CASE WHEN $2::text = 'READY' THEN clock_timestamp() ELSE ready_at END
		WHERE id = $1`, o.ID, to)
	if err != nil {
		return err
	}
	// Event types for these steps have the same names as the statuses.
	event := events.Event{OrderID: o.ID, Type: to, ActorID: user.ID}
	if user.Role == auth.Rider {
		event.RiderID = user.ID
	}
	if err := events.Add(ctx, tx, event); err != nil {
		return err
	}
	switch to {
	case ready:
		return dispatch.Enqueue(ctx, tx, o.ID)
	case delivered:
		return dispatch.FinishDelivery(ctx, tx, user.ID)
	}
	return nil
}

// Cancel cancels an order, frees its rider and, if it was paid, asks operations
// to refund it. It doesn't check who is asking. The caller must hold the lock on
// the order row and, after the commit, call live.OrderChanged and
// dispatch.WakeWaiting. An empty actorID means the system cancelled it.
func Cancel(ctx context.Context, tx pgx.Tx, orderID, actorID, reason string, paid bool, total float64) error {
	if _, err := tx.Exec(ctx, `UPDATE orders SET status = 'CANCELLED' WHERE id = $1`, orderID); err != nil {
		return err
	}
	details := map[string]any{}
	if reason != "" {
		details["reason"] = strings.ReplaceAll(reason, "\x00", "") // Postgres can't store this character
	}
	err := events.Add(ctx, tx, events.Event{OrderID: orderID, Type: events.Cancelled, ActorID: actorID, Details: details})
	if err != nil {
		return err
	}
	if paid {
		err := events.Add(ctx, tx, events.Event{OrderID: orderID, Type: events.AlertRefund, ActorID: actorID,
			Details: map[string]any{"amount": total}})
		if err != nil {
			return err
		}
	}
	return dispatch.CancelForOrder(ctx, tx, orderID)
}
