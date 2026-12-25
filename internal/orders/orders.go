// Package orders shows menus, creates orders and moves them through their
// states. Every change locks the order row first, so two requests for the same
// order run one after the other.
package orders

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/web"
)

const (
	placed    = "PLACED"
	accepted  = "ACCEPTED"
	ready     = "READY"
	pickedUp  = "PICKED_UP"
	delivered = "DELIVERED"
	cancelled = "CANCELLED"
)

type Order struct {
	ID           string     `json:"id"`
	Status       string     `json:"status" enum:"PLACED,ACCEPTED,READY,PICKED_UP,DELIVERED,CANCELLED"`
	Total        float64    `json:"total" doc:"Rupees, calculated from the menu" example:"529"`
	RestaurantID string     `json:"restaurant_id"`
	CustomerID   string     `json:"customer_id"`
	RiderID      *string    `json:"rider_id" doc:"Empty until a rider accepts"`
	Items        []Item     `json:"items"`
	Pickup       eta.Point  `json:"pickup" doc:"Where the restaurant is"`
	Dropoff      eta.Point  `json:"dropoff"`
	CreatedAt    time.Time  `json:"created_at"`
	PaidAt       *time.Time `json:"paid_at" doc:"Empty until the payment succeeds"`
	PromisedAt   *time.Time `json:"promised_at" doc:"The first ETA, saved at payment and never changed"`
}

// Item is a copy made when the order was placed, so menu changes can't alter it.
type Item struct {
	ItemID   string  `json:"item_id" doc:"As it was ordered. Empty for a dish sent with only a name and price"`
	Name     string  `json:"name"`
	Price    float64 `json:"price" doc:"Rupees for one"`
	Quantity int     `json:"quantity"`
}

type orderOutput struct {
	Status int
	Body   Order
}

type menuItem struct {
	ID    string  `json:"id" doc:"Send this as item_id when ordering"`
	Name  string  `json:"name" example:"Masala Dosa"`
	Price float64 `json:"price" doc:"Rupees" example:"120"`
}

type menuOutput struct {
	Body struct {
		Items []menuItem `json:"items"`
	}
}

// IDs must be 36 characters because Huma's "uuid" format also allows longer
// spellings, such as "urn:uuid:...", that Postgres would refuse.
type menuInput struct {
	ID string `path:"id" format:"uuid" minLength:"36" maxLength:"36" example:"00000000-0000-4000-8000-000000000002"`
}

type orderInput struct {
	ID string `path:"id" format:"uuid" minLength:"36" maxLength:"36"`
}

func Register(api huma.API, pool *pgxpool.Pool, rdb *redis.Client) {
	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "get-menu", Method: http.MethodGet, Path: "/api/restaurants/{id}/menu",
		Summary: "See what a restaurant sells", Tags: []string{"Orders"},
		Errors: []int{http.StatusNotFound},
	}), func(ctx context.Context, in *menuInput) (*menuOutput, error) {
		return menu(ctx, pool, in.ID)
	})

	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "create-order", Method: http.MethodPost, Path: "/api/orders",
		Summary: "Place an order", Tags: []string{"Orders"}, DefaultStatus: http.StatusCreated,
		Description: "Item IDs come from `GET /api/restaurants/{id}/menu`, and the server sets their prices. A dish that isn't on " +
			"the menu can be ordered with its `name` and `price` instead.\n\n" +
			"Send an `Idempotency-Key` header to make retries safe: repeating the same request with the same key " +
			"returns the first order with status 200 instead of creating another.",
	}, auth.Customer), func(ctx context.Context, in *createInput) (*orderOutput, error) {
		return create(ctx, pool, in)
	})

	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "get-order", Method: http.MethodGet, Path: "/api/orders/{id}",
		Summary: "See an order", Tags: []string{"Orders"},
		Description: "For the order's customer, its restaurant (once it is paid), its rider, and admins.",
		Errors:      []int{http.StatusNotFound},
	}), func(ctx context.Context, in *orderInput) (*orderOutput, error) {
		o, err := load(ctx, pool, in.ID, "")
		if err != nil {
			return nil, err
		}
		user := auth.From(ctx)
		if !involved(user, o) {
			return nil, web.Fail(http.StatusForbidden, "not_your_order", "This order isn't yours.")
		}
		if user.Role == auth.Restaurant && o.PaidAt == nil {
			return nil, errNotFound
		}
		return &orderOutput{Status: http.StatusOK, Body: o}, nil
	})

	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "change-order-status", Method: http.MethodPost, Path: "/api/orders/{id}/status",
		Summary: "Move an order to its next status, or cancel it", Tags: []string{"Orders"},
		Description: "The restaurant sets `ACCEPTED` (once the order is paid) and `READY`. " +
			"The assigned rider sets `PICKED_UP` and `DELIVERED`.\n\n" +
			"`CANCELLED` is allowed for the customer until the restaurant accepts, for the restaurant until the food " +
			"is ready, and for an admin until the rider picks it up. Any other move gets a 409.",
		Errors: []int{http.StatusNotFound, http.StatusConflict},
	}), func(ctx context.Context, in *statusInput) (*orderOutput, error) {
		return changeStatus(ctx, pool, rdb, in)
	})
}

func menu(ctx context.Context, pool *pgxpool.Pool, restaurantID string) (*menuOutput, error) {
	var exists bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM restaurants WHERE id = $1)`, restaurantID).Scan(&exists)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, web.Fail(http.StatusNotFound, "not_found", "There is no restaurant with this ID.")
	}
	// A query error also comes out of CollectRows, so one check is enough.
	rows, _ := pool.Query(ctx, `
		SELECT id::text, name, price::float8 FROM menu_items
		WHERE restaurant_id = $1 AND is_available ORDER BY name, id`, restaurantID)
	out := &menuOutput{}
	out.Body.Items, err = pgx.CollectRows(rows, pgx.RowToStructByPos[menuItem])
	return out, err
}

var errNotFound = web.Fail(http.StatusNotFound, "not_found", "There is no order with this ID.")

// load reads an order. Pass "FOR UPDATE" as lock to also lock its row until
// the transaction ends, or "" to only read.
func load(ctx context.Context, q db.Querier, orderID, lock string) (Order, error) {
	var o Order
	err := q.QueryRow(ctx, `
		SELECT id::text, status, total::float8, restaurant_id::text, customer_id::text, rider_id::text, items,
		       (SELECT lat FROM restaurants WHERE id = restaurant_id), (SELECT lng FROM restaurants WHERE id = restaurant_id),
		       dropoff_lat, dropoff_lng, created_at, paid_at, promised_at
		FROM orders WHERE id = $1 `+lock, orderID).Scan(
		&o.ID, &o.Status, &o.Total, &o.RestaurantID, &o.CustomerID, &o.RiderID, &o.Items,
		&o.Pickup.Lat, &o.Pickup.Lng, &o.Dropoff.Lat, &o.Dropoff.Lng, &o.CreatedAt, &o.PaidAt, &o.PromisedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, errNotFound
	}
	return o, err
}

// involved reports whether the order belongs to this user. Admins see all.
func involved(u auth.User, o Order) bool {
	switch u.Role {
	case auth.Admin:
		return true
	case auth.Customer:
		return o.CustomerID == u.ID
	case auth.Restaurant:
		return o.RestaurantID == u.ID
	case auth.Rider:
		return o.RiderID != nil && *o.RiderID == u.ID
	}
	return false
}
