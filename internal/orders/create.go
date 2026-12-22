package orders

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/events"
	"github.com/rirzoo/tomato/internal/web"
)

const maxQuantity = 50 // of one dish; keep in step with the tag below

type createInput struct {
	Key  string `header:"Idempotency-Key" maxLength:"200" pattern:"^[ -~]*$" doc:"Any unique text, such as a UUID. Reuse it when retrying the same order"`
	Body createBody
}

type createBody struct {
	RestaurantID string     `json:"restaurant_id" format:"uuid" minLength:"36" maxLength:"36" example:"00000000-0000-4000-8000-000000000002"`
	Items        []wanted   `json:"items" minItems:"1" maxItems:"50"`
	Dropoff      *eta.Point `json:"dropoff,omitempty" doc:"Where to deliver. Leave it out to use the customer's home"`
}

type wanted struct {
	ItemID   string `json:"item_id" format:"uuid" minLength:"36" maxLength:"36" example:"00000000-0000-4000-8000-000000000011"`
	Quantity int    `json:"quantity" minimum:"1" maximum:"50" example:"2"`
}

// normalise writes the same order in the same way every time: IDs in lower
// case, each item once, sorted. Its hash then changes only if the order does.
func normalise(b createBody) createBody {
	quantities := map[string]int{}
	for _, item := range b.Items {
		quantities[strings.ToLower(item.ItemID)] += item.Quantity
	}
	items := make([]wanted, 0, len(quantities))
	for id, quantity := range quantities {
		items = append(items, wanted{id, quantity})
	}
	slices.SortFunc(items, func(a, b wanted) int { return cmp.Compare(a.ItemID, b.ItemID) })
	return createBody{RestaurantID: strings.ToLower(b.RestaurantID), Items: items, Dropoff: b.Dropoff}
}

func create(ctx context.Context, pool *pgxpool.Pool, in *createInput) (*orderOutput, error) {
	request := normalise(in.Body)
	itemIDs, quantities := []string{}, []int{}
	for _, item := range request.Items {
		if item.Quantity > maxQuantity {
			return nil, web.Fail(http.StatusUnprocessableEntity, "invalid_input", "You can order at most 50 of one item.")
		}
		itemIDs = append(itemIDs, item.ItemID)
		quantities = append(quantities, item.Quantity)
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	customerID := auth.From(ctx).ID

	out := &orderOutput{Status: http.StatusCreated}
	err = db.InTx(ctx, pool, func(tx pgx.Tx) error {
		dropoff, err := dropoffFor(ctx, tx, customerID, request.Dropoff)
		if err != nil {
			return err
		}
		// One statement prices and saves the order. HAVING drops it if any item
		// wasn't found. If a request with the same key is running, Postgres
		// waits for it here, and then does nothing if that one was saved.
		var orderID string
		err = tx.QueryRow(ctx, `
			INSERT INTO orders (customer_id, restaurant_id, items, total, dropoff_lat, dropoff_lng, idempotency_key, request_hash)
			SELECT $1, $2,
			       jsonb_agg(jsonb_build_object('item_id', m.id, 'name', m.name, 'price', m.price, 'quantity', w.quantity) ORDER BY m.name, m.id),
			       sum(m.price * w.quantity), $5, $6, NULLIF($7, ''), $8
			FROM unnest($3::uuid[], $4::int[]) AS w (item_id, quantity)
			JOIN menu_items m ON m.id = w.item_id AND m.restaurant_id = $2 AND m.is_available
			HAVING count(*) = cardinality($3::uuid[])
			ON CONFLICT ON CONSTRAINT one_order_per_key DO NOTHING
			RETURNING id::text`,
			customerID, request.RestaurantID, itemIDs, quantities, dropoff.Lat, dropoff.Lng, in.Key, hash).Scan(&orderID)
		if errors.Is(err, pgx.ErrNoRows) {
			// Look for the first order before blaming the items: a retry must
			// still work after an item has sold out.
			out.Status = http.StatusOK
			out.Body, err = original(ctx, tx, customerID, in.Key, hash)
			return err
		}
		if err != nil {
			return err
		}
		if err := events.Add(ctx, tx, events.Event{OrderID: orderID, Type: events.Placed, ActorID: customerID}); err != nil {
			return err
		}
		out.Body, err = load(ctx, tx, orderID, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// dropoffFor uses the address in the request, or else the customer's home.
func dropoffFor(ctx context.Context, tx pgx.Tx, customerID string, given *eta.Point) (eta.Point, error) {
	if given != nil {
		return *given, nil
	}
	var lat, lng *float64
	err := tx.QueryRow(ctx, `SELECT home_lat, home_lng FROM users WHERE id = $1`, customerID).Scan(&lat, &lng)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return eta.Point{}, err
	}
	if lat == nil || lng == nil {
		return eta.Point{}, web.Fail(http.StatusUnprocessableEntity, "dropoff_missing",
			"Send a dropoff: this customer has no home address.")
	}
	return eta.Point{Lat: *lat, Lng: *lng}, nil
}

// original finds the order that this idempotency key already created. If there
// is none, the order wasn't saved because of its items.
func original(ctx context.Context, tx pgx.Tx, customerID, key, hash string) (Order, error) {
	var orderID, firstHash string
	err := tx.QueryRow(ctx, `SELECT id::text, request_hash FROM orders WHERE customer_id = $1 AND idempotency_key = $2`,
		customerID, key).Scan(&orderID, &firstHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, web.Fail(http.StatusUnprocessableEntity, "item_unavailable",
			"At least one item isn't available at this restaurant. See its menu for current items.")
	}
	if err != nil {
		return Order{}, err
	}
	if firstHash != hash {
		return Order{}, web.Fail(http.StatusUnprocessableEntity, "idempotency_key_reused",
			"This Idempotency-Key was already used for a different order. Use a new key.")
	}
	return load(ctx, tx, orderID, "")
}
