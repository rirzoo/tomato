package orders_test

import (
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/danielgtaylor/huma/v2"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/orders"
	"github.com/rirzoo/tomato/internal/testkit"
)

type object = map[string]any

func setup(t *testing.T) (*testkit.Kit, *httptest.Server) {
	k := testkit.New(t, "orders", 2)
	return k, k.Server(func(api huma.API) { orders.Register(api, k.Pool, k.RDB) })
}

func code(reply object) any {
	e, _ := reply["error"].(object)
	return e["code"]
}

func count(k *testkit.Kit, sql string, args ...any) (n int) {
	k.Scan(&n, `SELECT count(*) FROM `+sql, args...)
	return n
}

// assign gives an order to the rider the way an accepted offer does.
func assign(k *testkit.Kit, orderID, riderID string) {
	k.Exec(`UPDATE orders SET rider_id = $2 WHERE id = $1`, orderID, riderID)
	k.Exec(`UPDATE riders SET slots_in_use = slots_in_use + 1 WHERE id = $1`, riderID)
	k.Exec(`INSERT INTO offers (order_id, rider_id, status, offered_at, expires_at)
		VALUES ($1, $2, 'ACCEPTED', now(), now() + interval '30 s')`, orderID, riderID)
}

func order(restaurantID string, items ...object) object {
	return object{"restaurant_id": restaurantID, "items": items}
}

func TestMenu(t *testing.T) {
	k, server := setup(t)
	restaurant := k.Restaurant(testkit.Center)
	item, hidden := k.MenuItem(restaurant, 99.5), k.MenuItem(restaurant, 50)
	k.Exec(`UPDATE menu_items SET is_available = false WHERE id = $1`, hidden)
	token := k.Token(k.Customer(), auth.Customer)

	status, reply := k.Call(server, "GET", "/api/restaurants/"+restaurant+"/menu", token, nil)
	items, _ := reply["items"].([]any)
	if status != 200 || len(items) != 1 {
		t.Fatalf("want one available item: %d %v", status, reply)
	}
	if got := items[0].(object); got["id"] != item || got["name"] != "Test dish" || got["price"] != 99.5 {
		t.Errorf("wrong item: %v", got)
	}
	if status, _ := k.Call(server, "GET", "/api/restaurants/"+item+"/menu", token, nil); status != 404 {
		t.Errorf("unknown restaurant: want 404, got %d", status)
	}
	for _, id := range []string{"nonsense", "urn:uuid:" + restaurant} {
		if status, _ := k.Call(server, "GET", "/api/restaurants/"+id+"/menu", token, nil); status != 422 {
			t.Errorf("ID %q: want 422, got %d", id, status)
		}
	}
	if status, _ := k.Call(server, "GET", "/api/restaurants/"+restaurant+"/menu", "", nil); status != 401 {
		t.Errorf("no login: want 401, got %d", status)
	}
}

func TestServerSetsThePrice(t *testing.T) {
	k, server := setup(t)
	restaurant := k.Restaurant(testkit.Center)
	a, b := k.MenuItem(restaurant, 99.9), k.MenuItem(restaurant, 50)
	token := k.Token(k.Customer(), auth.Customer)

	body := order(restaurant, object{"item_id": a, "quantity": 1, "price": 1}, object{"item_id": b, "quantity": 1},
		object{"item_id": strings.ToUpper(a), "quantity": 2})
	body["total"], body["surprise"] = 1, "ignored"
	status, reply := k.Call(server, "POST", "/api/orders", token, body)
	if status != 201 || reply["status"] != "PLACED" || reply["total"] != 349.7 || reply["rider_id"] != nil {
		t.Fatalf("want a PLACED order for 349.7: %d %v", status, reply)
	}
	if at := reply["pickup"].(map[string]any); at["lat"] != testkit.Center.Lat || at["lng"] != testkit.Center.Lng {
		t.Errorf("pickup isn't the restaurant's position: %v", at)
	}
	if items := reply["items"].([]any); len(items) != 2 {
		t.Errorf("the repeated item should be merged: %v", items)
	}
	if n := count(k, `order_events WHERE order_id = $1 AND type = 'PLACED'`, reply["id"]); n != 1 {
		t.Errorf("want one PLACED event, got %d", n)
	}
}

// The contest doesn't say how its tests name dishes, so any of these must work.
func TestDishesThatAreNotOnTheMenu(t *testing.T) {
	k, server := setup(t)
	restaurant := k.Restaurant(testkit.Center)
	onMenu := k.MenuItem(restaurant, 100)
	token := k.Token(k.Customer(), auth.Customer)
	for name, c := range map[string]struct {
		items []object
		total float64
	}{
		"name and price":            {[]object{{"name": "Vada Pav", "price": 45.5, "quantity": 2}}, 91},
		"their own ID":              {[]object{{"item_id": "dish-1", "name": "Vada Pav", "price": 40, "quantity": 1}}, 40},
		"mixed with the menu":       {[]object{{"item_id": onMenu, "name": "Cheap", "price": 1, "quantity": 1}, {"name": "Tea", "price": 20, "quantity": 1}}, 120},
		"same name, two prices":     {[]object{{"name": "Tea", "price": 10, "quantity": 1}, {"name": "Tea", "price": 20, "quantity": 1}}, 30},
		"a character we can't save": {[]object{{"name": "Te\x00a", "price": 10, "quantity": 1}}, 10},
		"the largest order":         {[]object{{"name": "Feast", "price": 10000, "quantity": 50}}, 500000},
	} {
		status, reply := k.Call(server, "POST", "/api/orders", token, order(restaurant, c.items...))
		if status != 201 || reply["total"] != c.total || len(reply["items"].([]any)) != len(c.items) {
			t.Errorf("%s: want 201 and %v, got %d %v", name, c.total, status, reply)
		}
	}
}

func TestInvalidOrders(t *testing.T) {
	k, server := setup(t)
	restaurant := k.Restaurant(testkit.Center)
	good, gone := k.MenuItem(restaurant, 100), k.MenuItem(restaurant, 100)
	k.Exec(`UPDATE menu_items SET is_available = false WHERE id = $1`, gone)
	foreign := k.MenuItem(k.Restaurant(testkit.Center), 100)
	customer := k.Customer()
	token := k.Token(customer, auth.Customer)
	line := func(id string, quantity int) object { return object{"item_id": id, "quantity": quantity} }
	farAway := order(restaurant, line(good, 1))
	farAway["dropoff"] = object{"lat": 200, "lng": 0}

	for name, c := range map[string]struct {
		body object
		code string
	}{
		"unavailable item":    {order(restaurant, line(good, 1), line(gone, 1)), "item_unavailable"},
		"foreign item":        {order(restaurant, line(good, 1), line(foreign, 1)), "item_unavailable"},
		"sold out, own price": {order(restaurant, object{"item_id": gone, "name": "X", "price": 5, "quantity": 1}), "item_unavailable"},
		"name without price":  {order(restaurant, object{"name": "Tea", "quantity": 1}), "item_unavailable"},
		"price without name":  {order(restaurant, object{"price": 10, "quantity": 1}), "item_unavailable"},
		"blank name":          {order(restaurant, object{"name": " ", "price": 10, "quantity": 1}), "item_unavailable"},
		"price rounds to 0":   {order(restaurant, object{"name": "Tea", "price": 0.001, "quantity": 1}), "item_unavailable"},
		"negative price":      {order(restaurant, object{"name": "Tea", "price": -5, "quantity": 1}), "invalid_input"},
		"price too high":      {order(restaurant, object{"name": "Tea", "price": 10001, "quantity": 1}), "invalid_input"},
		"unknown restaurant":  {order(customer, object{"name": "Tea", "price": 10, "quantity": 1}), "item_unavailable"},
		"no items":            {object{"restaurant_id": restaurant, "items": []object{}}, "invalid_input"},
		"quantity 0":          {order(restaurant, line(good, 0)), "invalid_input"},
		"quantity 51":         {order(restaurant, line(good, 51)), "invalid_input"},
		"51 after merging":    {order(restaurant, line(good, 50), line(good, 1)), "invalid_input"},
		"dropoff off the map": {farAway, "invalid_input"},
	} {
		status, reply := k.Call(server, "POST", "/api/orders", token, c.body)
		if status != 422 || code(reply) != c.code {
			t.Errorf("%s: want 422 %s, got %d %v", name, c.code, status, reply)
		}
	}
	if n := count(k, `orders WHERE customer_id = $1`, customer); n != 0 {
		t.Errorf("rejected orders were saved: %d", n)
	}

	k.Exec(`UPDATE users SET home_lat = NULL WHERE id = $1`, customer)
	body := order(restaurant, line(good, 1))
	if status, reply := k.Call(server, "POST", "/api/orders", token, body); status != 422 || code(reply) != "dropoff_missing" {
		t.Errorf("no dropoff and no home: %d %v", status, reply)
	}
	body["dropoff"] = object{"lat": 12.9, "lng": 77.6}
	status, reply := k.Call(server, "POST", "/api/orders", token, body)
	if got, _ := reply["dropoff"].(object); status != 201 || got["lat"] != 12.9 || got["lng"] != 77.6 {
		t.Errorf("own dropoff: %d %v", status, reply)
	}
	if status, _ := k.Call(server, "POST", "/api/orders", k.Token(restaurant, auth.Restaurant), body); status != 403 {
		t.Errorf("a restaurant can't order: want 403, got %d", status)
	}
}

func TestIdempotencyKey(t *testing.T) {
	k, server := setup(t)
	restaurant := k.Restaurant(testkit.Center)
	item, other := k.MenuItem(restaurant, 100), k.MenuItem(restaurant, 100)
	customer := k.Customer()
	token := k.Token(customer, auth.Customer)
	body := order(restaurant, object{"item_id": item, "quantity": 1}, object{"item_id": other, "quantity": 1})

	// 20 identical requests at the same moment.
	statuses, ids := make([]int, 20), make([]any, 20)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			status, reply := k.Call(server, "POST", "/api/orders", token, body, "Idempotency-Key", "same")
			statuses[i], ids[i] = status, reply["id"]
		})
	}
	wg.Wait()
	created := 0
	for i := range 20 {
		if statuses[i] == 201 {
			created++
		} else if statuses[i] != 200 {
			t.Errorf("request %d got %d", i, statuses[i])
		}
		if ids[i] == nil || ids[i] != ids[0] {
			t.Errorf("request %d returned order %v, not %v", i, ids[i], ids[0])
		}
	}
	if saved := count(k, `orders WHERE customer_id = $1`, customer); created != 1 || saved != 1 {
		t.Fatalf("want one order, got %d replies with 201 and %d saved", created, saved)
	}
	if n := count(k, `order_events WHERE order_id = $1`, ids[0]); n != 1 {
		t.Errorf("want one event, got %d", n)
	}

	// The same order in another item order, after an item has sold out.
	k.Exec(`UPDATE menu_items SET is_available = false WHERE id = $1`, item)
	slices.Reverse(body["items"].([]object))
	status, reply := k.Call(server, "POST", "/api/orders", token, body, "Idempotency-Key", "same")
	if status != 200 || reply["id"] != ids[0] {
		t.Errorf("a retry must return the first order: %d %v", status, reply)
	}

	different := order(restaurant, object{"item_id": other, "quantity": 2})
	status, reply = k.Call(server, "POST", "/api/orders", token, different, "Idempotency-Key", "same")
	if status != 422 || code(reply) != "idempotency_key_reused" {
		t.Errorf("same key, different order: %d %v", status, reply)
	}
	// Keys belong to one customer, so someone else can use the same one.
	status, reply = k.Call(server, "POST", "/api/orders", k.Token(k.Customer(), auth.Customer), different, "Idempotency-Key", "same")
	if status != 201 {
		t.Errorf("another customer's key: %d %v", status, reply)
	}
	for name, key := range map[string]string{"too long": strings.Repeat("k", 201), "not plain text": "\xff"} {
		if status, _ := k.Call(server, "POST", "/api/orders", token, different, "Idempotency-Key", key); status != 422 {
			t.Errorf("key %s: want 422, got %d", name, status)
		}
	}
}

func TestWhoCanSeeAnOrder(t *testing.T) {
	k, server := setup(t)
	customer, restaurant, rider := k.Customer(), k.Restaurant(testkit.Center), k.Rider(2)
	unpaid, paid := k.Order(customer, restaurant, "PLACED"), k.Order(customer, restaurant, "READY")
	assign(k, paid, rider)

	for _, c := range []struct {
		who, role, order string
		want             int
	}{
		{customer, auth.Customer, unpaid, 200},
		{restaurant, auth.Restaurant, unpaid, 404},
		{restaurant, auth.Restaurant, paid, 200},
		{rider, auth.Rider, unpaid, 403},
		{rider, auth.Rider, paid, 200},
		{k.Admin(), auth.Admin, unpaid, 200},
		{k.Customer(), auth.Customer, paid, 403},
		{k.Restaurant(testkit.Center), auth.Restaurant, paid, 403},
		{k.Rider(2), auth.Rider, paid, 403},
		{customer, auth.Customer, customer, 404},
	} {
		if status, _ := k.Call(server, "GET", "/api/orders/"+c.order, k.Token(c.who, c.role), nil); status != c.want {
			t.Errorf("%s (order paid: %v): want %d, got %d", c.role, c.order == paid, c.want, status)
		}
	}
}

// Every role tries every move from every status on its own order.
func TestEveryMove(t *testing.T) {
	k, server := setup(t)
	customer, restaurant, rider := k.Customer(), k.Restaurant(testkit.Center), k.Rider(1000)
	tokens := map[string]string{
		"customer": k.Token(customer, "customer"), "restaurant": k.Token(restaurant, "restaurant"),
		"rider": k.Token(rider, "rider"), "admin": k.Token(k.Admin(), "admin"),
	}
	allowed := []string{
		"restaurant PLACED ACCEPTED",
		"restaurant ACCEPTED READY",
		"rider READY PICKED_UP",
		"rider PICKED_UP DELIVERED",
		"customer PLACED CANCELLED",
		"restaurant PLACED CANCELLED",
		"restaurant ACCEPTED CANCELLED",
		"admin PLACED CANCELLED",
		"admin ACCEPTED CANCELLED",
		"admin READY CANCELLED",
	}
	// Roles that may ask for a status at all get 409 at the wrong time; others get 403.
	mayAsk := map[string][]string{
		"ACCEPTED": {"restaurant"}, "READY": {"restaurant"}, "PICKED_UP": {"rider"}, "DELIVERED": {"rider"},
		"CANCELLED": {"customer", "restaurant", "admin"},
	}
	for _, from := range []string{"PLACED", "ACCEPTED", "READY", "PICKED_UP", "DELIVERED", "CANCELLED"} {
		for to, roles := range mayAsk {
			for role, token := range tokens {
				id := k.Order(customer, restaurant, "ACCEPTED")
				assign(k, id, rider)
				k.Exec(`UPDATE orders SET status = $2, ready_at = now() WHERE id = $1`, id, from)
				want, wantStatus := 403, from
				if slices.Contains(allowed, role+" "+from+" "+to) {
					want, wantStatus = 200, to
				} else if slices.Contains(roles, role) {
					want = 409
				}

				status, reply := k.Call(server, "POST", "/api/orders/"+id+"/status", token, object{"status": to})
				var saved string
				k.Scan(&saved, `SELECT status FROM orders WHERE id = $1`, id)
				if status != want || saved != wantStatus {
					t.Errorf("%s moves %s to %s: want %d and %s, got %d and %s", role, from, to, want, wantStatus, status, saved)
				}
				if want == 200 && reply["status"] != to {
					t.Errorf("%s moves %s to %s: reply says %v", role, from, to, reply["status"])
				}
				if want == 409 {
					e, _ := reply["error"].(object)
					if message, _ := e["message"].(string); e["code"] != "illegal_move" || !strings.Contains(message, from) {
						t.Errorf("409 must name the current status %s: %v", from, reply)
					}
				}
				events := count(k, `order_events WHERE order_id = $1 AND type = $2`, id, to)
				if (events == 1) != (want == 200) {
					t.Errorf("%s moves %s to %s: %d events", role, from, to, events)
				}
			}
		}
	}
}

func TestOthersCantChangeAnOrder(t *testing.T) {
	k, server := setup(t)
	customer, restaurant := k.Customer(), k.Restaurant(testkit.Center)
	unpaid := k.Order(customer, restaurant, "PLACED")
	isReady := k.Order(customer, restaurant, "READY")

	for _, c := range []struct {
		who, role, order, to string
	}{
		{k.Customer(), auth.Customer, unpaid, "CANCELLED"},
		{k.Restaurant(testkit.Center), auth.Restaurant, unpaid, "ACCEPTED"},
		{k.Rider(2), auth.Rider, isReady, "PICKED_UP"},
	} {
		status, _ := k.Call(server, "POST", "/api/orders/"+c.order+"/status", k.Token(c.who, c.role), object{"status": c.to})
		if status != 403 {
			t.Errorf("another %s: want 403, got %d", c.role, status)
		}
	}
	for _, to := range []string{"ACCEPTED", "CANCELLED"} {
		status, reply := k.Call(server, "POST", "/api/orders/"+unpaid+"/status", k.Token(restaurant, auth.Restaurant), object{"status": to})
		if status != 409 || code(reply) != "not_paid" {
			t.Errorf("%s before payment: want 409 not_paid, got %d %v", to, status, reply)
		}
	}
	status, _ := k.Call(server, "POST", "/api/orders/"+customer+"/status", k.Token(customer, auth.Customer), object{"status": "CANCELLED"})
	if status != 404 {
		t.Errorf("unknown order: want 404, got %d", status)
	}
}

// Ten identical requests at once: only one may move the order and queue it.
func TestReadyQueuesOneJob(t *testing.T) {
	k, server := setup(t)
	restaurant := k.Restaurant(testkit.Center)
	id := k.Order(k.Customer(), restaurant, "ACCEPTED")
	token := k.Token(restaurant, auth.Restaurant)
	statuses := make([]int, 10)
	var wg sync.WaitGroup
	for i := range statuses {
		wg.Go(func() {
			statuses[i], _ = k.Call(server, "POST", "/api/orders/"+id+"/status", token, object{"status": "READY"})
		})
	}
	wg.Wait()
	slices.Sort(statuses)
	if statuses[0] != 200 || statuses[1] != 409 || statuses[9] != 409 {
		t.Errorf("want one 200 and nine 409s, got %v", statuses)
	}
	n := count(k, `dispatch_jobs j JOIN orders o ON o.id = j.order_id AND o.ready_at = j.waiting_since WHERE o.id = $1`, id)
	if n != 1 {
		t.Errorf("want one job waiting since ready_at, got %d", n)
	}
}

func TestDeliveringFreesTheSlot(t *testing.T) {
	k, server := setup(t)
	rider := k.Rider(2)
	id := k.Order(k.Customer(), k.Restaurant(testkit.Center), "READY")
	assign(k, id, rider)
	for _, step := range []struct {
		to    string
		slots int
	}{{"PICKED_UP", 1}, {"DELIVERED", 0}, {"DELIVERED", 0}} {
		k.Call(server, "POST", "/api/orders/"+id+"/status", k.Token(rider, auth.Rider), object{"status": step.to})
		var slots int
		k.Scan(&slots, `SELECT slots_in_use FROM riders WHERE id = $1`, rider)
		if slots != step.slots {
			t.Errorf("after %s: want %d slots in use, got %d", step.to, step.slots, slots)
		}
	}
}

func TestCancelling(t *testing.T) {
	k, server := setup(t)
	customer, restaurant, rider := k.Customer(), k.Restaurant(testkit.Center), k.Rider(2)
	cancel := func(id, token string) {
		t.Helper()
		status, reply := k.Call(server, "POST", "/api/orders/"+id+"/status", token,
			object{"status": "CANCELLED", "reason": "changed\x00 my mind"})
		if status != 200 {
			t.Fatalf("cancel: %d %v", status, reply)
		}
	}
	alerts := func(id string) int {
		return count(k, `order_events WHERE order_id = $1 AND type = 'ALERT_REFUND' AND details->>'amount' = '100'`, id)
	}

	unpaid := k.Order(customer, restaurant, "PLACED")
	cancel(unpaid, k.Token(customer, auth.Customer))
	if n := alerts(unpaid); n != 0 {
		t.Errorf("an unpaid order needs no refund, got %d alerts", n)
	}
	var reason string
	k.Scan(&reason, `SELECT details->>'reason' FROM order_events WHERE order_id = $1 AND type = 'CANCELLED'`, unpaid)
	if reason != "changed my mind" {
		t.Errorf("wrong reason %q", reason)
	}

	paid := k.Order(customer, restaurant, "READY")
	assign(k, paid, rider)
	cancel(paid, k.Token(k.Admin(), auth.Admin))
	if n := alerts(paid); n != 1 {
		t.Errorf("want one refund alert, got %d", n)
	}
	var slots int
	k.Scan(&slots, `SELECT slots_in_use FROM riders WHERE id = $1`, rider)
	if open := count(k, `offers WHERE order_id = $1 AND status <> 'CANCELLED'`, paid); slots != 0 || open != 0 {
		t.Errorf("the rider should be free: %d slots in use, %d open offers", slots, open)
	}
}
