package db_test

import (
	"context"
	"strings"
	"testing"

	"github.com/rirzoo/tomato/internal/testkit"
)

// The code should never attempt any of these. If a bug does, Postgres refuses.
func TestDatabaseRefusesBrokenStates(t *testing.T) {
	k := testkit.New(t, "db", 9)
	restaurant, customer, rider := k.Restaurant(testkit.Center), k.Customer(), k.Rider(2)
	order := k.Order(customer, restaurant, "READY")
	unpaid := k.Order(customer, restaurant, "PLACED")
	k.Exec(`UPDATE orders SET idempotency_key = 'same' WHERE id = $1`, order)
	k.Exec(`INSERT INTO offers (order_id, rider_id, offered_at, expires_at) VALUES ($1, $2, now(), now())`, order, rider)

	for _, c := range []struct{ name, rule, sql string }{
		{"second live offer", "one_live_offer_per_order",
			`INSERT INTO offers (order_id, rider_id, status, offered_at, expires_at) VALUES ('` + order + `', '` + rider + `', 'ACCEPTED', now(), now())`},
		{"rider over capacity", "rider_within_capacity", `UPDATE riders SET slots_in_use = 3 WHERE id = '` + rider + `'`},
		{"negative slots", "rider_within_capacity", `UPDATE riders SET slots_in_use = -1 WHERE id = '` + rider + `'`},
		{"accepted but unpaid", "paid_before_accepted", `UPDATE orders SET status = 'ACCEPTED' WHERE id = '` + unpaid + `'`},
		{"picked up by nobody", "rider_before_pickup", `UPDATE orders SET status = 'PICKED_UP' WHERE id = '` + order + `'`},
		{"same idempotency key", "one_order_per_key", `UPDATE orders SET idempotency_key = 'same' WHERE id = '` + unpaid + `'`},
	} {
		_, err := k.Pool.Exec(context.Background(), c.sql)
		if err == nil || !strings.Contains(err.Error(), c.rule) {
			t.Errorf("%s: want rule %s to refuse it, got %v", c.name, c.rule, err)
		}
	}
}
