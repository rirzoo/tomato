package support

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/locations"
	"github.com/rirzoo/tomato/internal/progress"
)

const maxDelays = 100

type alert struct {
	ID        int64          `json:"id"`
	OrderID   string         `json:"order_id"`
	Type      string         `json:"type" example:"ALERT_REFUND"`
	RiderID   *string        `json:"rider_id"`
	Details   map[string]any `json:"details"`
	CreatedAt time.Time      `json:"created_at"`
}

type alertsInput struct {
	Limit  int   `query:"limit" default:"50" minimum:"1" maximum:"200"`
	Before int64 `query:"before" minimum:"1" doc:"Only alerts older than this ID. For the next page, send the last ID you received"`
}

type alertsOutput struct {
	Body struct {
		Alerts []alert `json:"alerts"`
	}
}

type delayedOrder struct {
	OrderID     string     `json:"order_id"`
	Status      string     `json:"status"`
	ETA         *time.Time `json:"eta" doc:"Null once delivered"`
	PromisedAt  time.Time  `json:"promised_at"`
	MinutesLate int        `json:"minutes_late" doc:"Expected minutes if the order is still on its way"`
	Reason      Reason     `json:"reason"`
}

type delaysOutput struct {
	Body struct {
		Orders []delayedOrder `json:"orders"`
	}
}

func registerOps(api huma.API, pool *pgxpool.Pool, store *locations.Store) {
	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "list-alerts", Method: http.MethodGet, Path: "/api/ops/alerts",
		Summary: "Problems that need a person, newest first", Tags: []string{"Operations"},
		Errors: []int{http.StatusUnprocessableEntity},
	}, auth.Admin), func(ctx context.Context, in *alertsInput) (*alertsOutput, error) {
		rows, err := pool.Query(ctx, `
			SELECT id, order_id::text, type, rider_id::text, details, created_at
			FROM order_events
			WHERE type LIKE 'ALERT\_%' AND ($1::bigint = 0 OR id < $1)
			ORDER BY id DESC LIMIT $2`, in.Before, in.Limit)
		if err != nil {
			return nil, err
		}
		out := &alertsOutput{}
		out.Body.Alerts, err = pgx.CollectRows(rows, pgx.RowToStructByPos[alert])
		return out, err
	})

	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "list-delays", Method: http.MethodGet, Path: "/api/ops/delays",
		Summary: "Late orders and why, worst first", Tags: []string{"Operations"},
		Description: "Unfinished orders that are late or expected to be, and orders delivered late in the last 24 hours. At most 100.",
	}, auth.Admin), func(ctx context.Context, _ *struct{}) (*delaysOutput, error) {
		late, err := lateDeliveries(ctx, pool)
		if err != nil {
			return nil, err
		}
		running, err := lateRunning(ctx, pool, store)
		if err != nil {
			return nil, err
		}
		late = append(late, running...)
		slices.SortFunc(late, func(a, b delayedOrder) int { return cmp.Compare(b.MinutesLate, a.MinutesLate) })
		late = late[:min(len(late), maxDelays)]

		ids := make([]string, len(late))
		for i, o := range late {
			ids[i] = o.OrderID
		}
		reasons, err := readReasons(ctx, pool, ids)
		if err != nil {
			return nil, err
		}
		for i := range late {
			late[i].Reason = reasons[late[i].OrderID]
		}
		out := &delaysOutput{}
		out.Body.Orders = late
		return out, nil
	})
}

func lateDeliveries(ctx context.Context, pool *pgxpool.Pool) ([]delayedOrder, error) {
	rows, err := pool.Query(ctx, `
		SELECT o.id::text, o.promised_at, e.created_at
		FROM orders o JOIN order_events e ON e.order_id = o.id AND e.type = 'DELIVERED'
		WHERE o.status = 'DELIVERED' AND e.created_at > now() - interval '24 hours' AND e.created_at > o.promised_at + interval '1 minute'
		ORDER BY e.created_at - o.promised_at DESC LIMIT $1`, maxDelays)
	if err != nil {
		return nil, err
	}
	late := []delayedOrder{}
	var id string
	var promised, arrived time.Time
	_, err = pgx.ForEachRow(rows, []any{&id, &promised, &arrived}, func() error {
		late = append(late, delayedOrder{
			OrderID: id, Status: "DELIVERED", PromisedAt: promised, MinutesLate: minutesUntil(promised, arrived),
		})
		return nil
	})
	return late, err
}

// lateRunning needs a few small queries per order, because an ETA depends on
// where the rider is. So it looks only at the 100 unfinished orders that were
// promised earliest. With more than that, one promised later but expected to
// be very late can be missing until its turn comes.
func lateRunning(ctx context.Context, pool *pgxpool.Pool, store *locations.Store) ([]delayedOrder, error) {
	rows, err := pool.Query(ctx, `
		SELECT id::text FROM orders
		WHERE status IN ('PLACED', 'ACCEPTED', 'READY', 'PICKED_UP') AND promised_at IS NOT NULL
		ORDER BY promised_at LIMIT $1`, maxDelays)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	var late []delayedOrder
	for _, id := range ids {
		p, err := progress.Read(ctx, pool, store, id)
		if err != nil {
			return nil, err
		}
		if p.Late && p.ETA != nil { // no ETA: it finished while we were reading
			late = append(late, delayedOrder{
				OrderID: id, Status: p.Status, ETA: p.ETA, PromisedAt: *p.PromisedAt,
				MinutesLate: minutesUntil(*p.PromisedAt, *p.ETA),
			})
		}
	}
	return late, nil
}
