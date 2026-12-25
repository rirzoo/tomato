package orders

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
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

// wanted is one line of an order: a dish from the menu, by its ID, or any other
// dish, by name and price. The contest doesn't say what its test orders look
// like, so we take both. With a menu ID, the price is always ours.
type wanted struct {
	ItemID   string  `json:"item_id,omitempty" maxLength:"100" example:"00000000-0000-4000-8000-000000000011" doc:"From the restaurant's menu"`
	Quantity int     `json:"quantity" minimum:"1" maximum:"50" example:"2"`
	Name     string  `json:"name,omitempty" maxLength:"200" doc:"For a dish that isn't on the menu. Ignored if item_id is"`
	Price    float64 `json:"price,omitempty" minimum:"0" maximum:"10000" doc:"Rupees for one. For a dish that isn't on the menu. Ignored if item_id is on it"`
}

// normalise writes the same order in the same way every time: IDs in lower
// case, each item once, sorted. Its hash then changes only if the order does.
func normalise(b createBody) createBody {
	clean := func(s string) string { // Postgres can't store the character \x00
		return strings.TrimSpace(strings.ReplaceAll(s, "\x00", ""))
	}
	merged := map[wanted]wanted{}
	for _, item := range b.Items {
		item.ItemID, item.Name = strings.ToLower(clean(item.ItemID)), clean(item.Name)
		dish := wanted{ItemID: item.ItemID} // the same ID is the same dish
		if item.ItemID == "" {
			dish = wanted{Name: item.Name, Price: item.Price}
		}
		if first, repeated := merged[dish]; repeated {
			first.Quantity += item.Quantity
			item = first
		}
		merged[dish] = item
	}
	items := slices.Collect(maps.Values(merged))
	slices.SortFunc(items, func(a, b wanted) int {
		return cmp.Or(cmp.Compare(a.ItemID, b.ItemID), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Price, b.Price))
	})
	return createBody{RestaurantID: strings.ToLower(b.RestaurantID), Items: items, Dropoff: b.Dropoff}
}

func create(ctx context.Context, pool *pgxpool.Pool, in *createInput) (*orderOutput, error) {
	request := normalise(in.Body)
	itemIDs, quantities, names, prices := []string{}, []int{}, []string{}, []float64{}
	for _, item := range request.Items {
		if item.Quantity > maxQuantity {
			return nil, web.Fail(http.StatusUnprocessableEntity, "invalid_input", "You can order at most 50 of one item.")
		}
		itemIDs = append(itemIDs, item.ItemID)
		quantities = append(quantities, item.Quantity)
		names = append(names, item.Name)
		prices = append(prices, item.Price)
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
		// is sold out, or is neither on the menu nor sent with a name and price. If a request with the same key is running, Postgres
		// waits for it here, and then does nothing if that one was saved.
		var orderID string
		err = tx.QueryRow(ctx, `
			INSERT INTO orders (customer_id, restaurant_id, items, total, dropoff_lat, dropoff_lng, idempotency_key, request_hash)
			SELECT $1, $2,
			       jsonb_agg(jsonb_build_object('item_id', w.item_id, 'name', dish.name, 'price', dish.price, 'quantity', w.quantity) ORDER BY dish.name, w.item_id),
			       sum(dish.price * w.quantity), $5, $6, NULLIF($7, ''), $8
			FROM restaurants r
			CROSS JOIN unnest($3::text[], $4::int[], $9::text[], $10::float8[]) AS w (item_id, quantity, name, price)
			LEFT JOIN menu_items m ON m.restaurant_id = r.id AND m.id::text = w.item_id
			CROSS JOIN LATERAL (SELECT COALESCE(m.name, w.name) AS name, COALESCE(m.price, w.price::numeric(10, 2)) AS price) dish
			WHERE r.id = $2 AND COALESCE(m.is_available, w.name <> '' AND dish.price > 0)
			HAVING count(*) = cardinality($3::text[])
			ON CONFLICT ON CONSTRAINT one_order_per_key DO NOTHING
			RETURNING id::text`,
			customerID, request.RestaurantID, itemIDs, quantities, dropoff.Lat, dropoff.Lng, in.Key, hash, names, prices).Scan(&orderID)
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
			"At least one item isn't available at this restaurant. Use an item_id from its menu, or send a name and a price.")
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
