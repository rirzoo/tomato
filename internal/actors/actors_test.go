package actors_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/rirzoo/tomato/internal/actors"
	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/orders"
	"github.com/rirzoo/tomato/internal/testkit"
)

type object = map[string]any

func setup(t *testing.T, enabled bool) (*testkit.Kit, *httptest.Server) {
	k := testkit.New(t, "actors", 3)
	return k, k.Server(func(api huma.API) {
		actors.Register(api, k.Pool, testkit.Secret, enabled)
		orders.Register(api, k.Pool, k.RDB)
		auth.Register(api, k.Pool, testkit.Secret)
	})
}

func keys(o object) []string { return slices.Sorted(maps.Keys(o)) }

func TestActorsCanOrder(t *testing.T) {
	k, server := setup(t, true)
	near := eta.Point{Lat: 28.6139, Lng: 77.209}
	status, reply := k.Call(server, "POST", "/api/eval/actors", "",
		object{"riders": 3, "restaurants": 2, "customers": 4, "near": near, "rider_capacity": 5})
	if status != 200 || !slices.Equal(keys(reply), []string{"customers", "restaurants", "riders"}) {
		t.Fatalf("wrong reply: %d %v", status, reply)
	}
	first := map[string]object{}
	for group, want := range map[string]struct {
		count int
		keys  []string
	}{
		"riders": {3, []string{"capacity", "id", "token"}}, "restaurants": {2, []string{"id", "token"}}, "customers": {4, []string{"id", "token"}},
	} {
		list := reply[group].([]any)
		if len(list) != want.count {
			t.Fatalf("%s: want %d, got %d", group, want.count, len(list))
		}
		first[group] = list[0].(object)
		if !slices.Equal(keys(first[group]), want.keys) {
			t.Errorf("%s have fields %v, want %v", group, keys(first[group]), want.keys)
		}
	}
	if first["riders"]["capacity"] != 5.0 {
		t.Errorf("wrong capacity: %v", first["riders"])
	}

	restaurant, customer := first["restaurants"]["id"].(string), first["customers"]["id"].(string)
	token := first["customers"]["token"].(string)
	status, reply = k.Call(server, "GET", "/api/restaurants/"+restaurant+"/menu", token, nil)
	items, _ := reply["items"].([]any)
	if status != 200 || len(items) != 5 {
		t.Fatalf("want a menu of 5: %d %v", status, reply)
	}
	status, reply = k.Call(server, "POST", "/api/orders", token, object{"restaurant_id": restaurant,
		"items": []object{{"item_id": items[0].(object)["id"], "quantity": 1}}})
	if status != 201 {
		t.Fatalf("a test customer should be able to order without a dropoff: %d %v", status, reply)
	}

	var at, home eta.Point
	k.Scan(&at.Lat, `SELECT lat FROM restaurants WHERE id = $1`, restaurant)
	k.Scan(&at.Lng, `SELECT lng FROM restaurants WHERE id = $1`, restaurant)
	k.Scan(&home.Lat, `SELECT home_lat FROM users WHERE id = $1`, customer)
	k.Scan(&home.Lng, `SELECT home_lng FROM users WHERE id = $1`, customer)
	if a, b := eta.DistanceKm(near, at), eta.DistanceKm(near, home); a > 1.01 || b > 3.01 {
		t.Errorf("too far from the requested point: restaurant %.2f km, home %.2f km", a, b)
	}
}

func TestActorLimits(t *testing.T) {
	k, server := setup(t, true)
	status, reply := k.Call(server, "POST", "/api/eval/actors", "", object{"riders": 1})
	raw, _ := json.Marshal(reply["customers"])
	if status != 200 || string(raw) != "[]" || reply["riders"].([]any)[0].(object)["capacity"] != 2.0 {
		t.Errorf("want one rider with capacity 2 and empty lists: %d %v", status, reply)
	}
	status, reply = k.Call(server, "POST", "/api/eval/actors", "", object{})
	raw, _ = json.Marshal(reply["riders"])
	if status != 200 || string(raw) != "[]" {
		t.Errorf("no riders must be an empty list: %d %v", status, reply)
	}
	for _, body := range []object{{"riders": 501}, {"customers": -1}, {"rider_capacity": 0}, {"rider_capacity": 21},
		{"near": object{"lat": 100, "lng": 0}}} {
		if status, _ := k.Call(server, "POST", "/api/eval/actors", "", body); status != 422 {
			t.Errorf("%v: want 422, got %d", body, status)
		}
	}
	// The edge of the allowed map must not push anyone outside it.
	edge := object{"restaurants": 20, "customers": 20, "near": object{"lat": 85, "lng": 180}}
	if status, reply := k.Call(server, "POST", "/api/eval/actors", "", edge); status != 200 {
		t.Errorf("edge of the map: %d %v", status, reply)
	}

	start := time.Now()
	status, _ = k.Call(server, "POST", "/api/eval/actors", "", object{"riders": 500, "restaurants": 500, "customers": 500})
	took := time.Since(start)
	t.Logf("500 of each took %v", took)
	if status != 200 || took > 5*time.Second { // generous, so a busy machine doesn't fail the test
		t.Errorf("500 of each: %d in %v", status, took)
	}
}

func TestActorsDisabled(t *testing.T) {
	k, server := setup(t, false)
	if status, _ := k.Call(server, "POST", "/api/eval/actors", "", object{"riders": 1}); status != 404 {
		t.Errorf("want 404, got %d", status)
	}
}

func TestSeedDemo(t *testing.T) {
	k, server := setup(t, true)
	// Password hashing is slow on purpose, so this test does it as little as it can.
	seed := func(password string) (users int) {
		if err := actors.SeedDemo(context.Background(), k.Pool, password); err != nil {
			t.Fatal(err)
		}
		k.Scan(&users, `SELECT count(*) FROM users WHERE email LIKE '%@tomato.test' AND password_hash <> 'untouched'`)
		return users
	}
	k.Exec(`UPDATE users SET password_hash = 'untouched' WHERE email LIKE '%@tomato.test'`) // left by an earlier run
	if n := seed(""); n != 0 {
		t.Fatalf("an empty password must do nothing, but it set %d users", n)
	}
	seed("first")
	seed("second")
	status, reply := k.Call(server, "POST", "/api/auth/login", "", object{"email": "customer@tomato.test", "password": "second"})
	if status != 200 || reply["role"] != "customer" {
		t.Fatalf("login: %d %v", status, reply)
	}
	var complete bool
	k.Scan(&complete, `
		SELECT count(*) = 4 AND count(DISTINCT password_hash) = 1 AND bool_and(email = role || '@tomato.test')
		FROM users WHERE email LIKE '%@tomato.test'`)
	if !complete {
		t.Error("want one demo user per role, all with the new password")
	}

	// The example in /docs must work as it is.
	_, docs := k.Call(server, "GET", "/openapi.json", "", nil)
	schemas := docs["components"].(object)["schemas"].(object)
	example := func(schema, field string) any {
		return schemas[schema].(object)["properties"].(object)[field].(object)["examples"].([]any)[0]
	}
	status, reply = k.Call(server, "POST", "/api/orders", reply["token"].(string), object{
		"restaurant_id": example("CreateBody", "restaurant_id"),
		"items":         []object{{"item_id": example("Wanted", "item_id"), "quantity": example("Wanted", "quantity")}},
	})
	if status != 201 || reply["total"] != 240.0 {
		t.Errorf("the docs example doesn't work: %d %v", status, reply)
	}
}
