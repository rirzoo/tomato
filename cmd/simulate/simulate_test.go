package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/testkit"
)

// fake is a tiny Tomato server in memory. Setting bug makes it misbehave in one
// way, to prove that the simulator notices.
type fake struct {
	bug string

	mu      sync.Mutex
	n       int // for new IDs
	orders  map[string]*fakeOrder
	keys    map[string]string // customer + idempotency key -> order
	offers  []*fakeOffer
	at      map[string]point
	flaky   map[string]bool // requests whose first reply was "lost"
	streams int
}

type fakeOrder struct {
	id, customer, restaurant, status, rider string
	paid                                    bool
}

type fakeOffer struct {
	id, order, rider, status string
	expires                  time.Time
}

const (
	fakeTTL      = 200 * time.Millisecond
	fakeCapacity = 2
)

func (f *fake) id(prefix string) string { f.n++; return fmt.Sprintf("%s-%d", prefix, f.n) }

func (f *fake) load(rider string) (n int) {
	for _, o := range f.offers {
		if o.rider == rider && (o.status == "PENDING" || o.status == "ACCEPTED" && f.orders[o.order].status != "DELIVERED") {
			n++
		}
	}
	return n
}

// dispatch offers waiting orders to the rider who is asking.
func (f *fake) dispatch(rider string) {
	for _, o := range f.offers {
		if o.status == "PENDING" && time.Now().After(o.expires) {
			o.status = "EXPIRED"
		}
	}
	for _, order := range f.orders {
		live := 0
		mine := false
		for _, o := range f.offers {
			if o.order == order.id && (o.status == "PENDING" || o.status == "ACCEPTED") {
				live++
				mine = mine || o.rider == rider
			}
		}
		allowed, capacity := 1, fakeCapacity
		if f.bug == "double" {
			allowed = 2
		}
		if f.bug == "capacity" {
			capacity = 3
		}
		if order.status == "READY" && !mine && live < allowed && f.load(rider) < capacity {
			f.offers = append(f.offers, &fakeOffer{f.id("offer"), order.id, rider, "PENDING", time.Now().Add(fakeTTL)})
		}
	}
}

func (f *fake) handler() http.Handler {
	mux := http.NewServeMux()
	// Every handler runs under the lock. The login token is simply the user's ID.
	handle := func(pattern string, fn func(r *http.Request, user string, body []byte) (int, any)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			status, reply := fn(r, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), body)
			f.mu.Unlock()
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(reply)
		})
	}
	type m = map[string]any

	handle("POST /api/eval/actors", func(r *http.Request, _ string, body []byte) (int, any) {
		var in struct{ Riders, Restaurants, Customers int }
		json.Unmarshal(body, &in)
		many := func(prefix string, n int) (list []m) {
			for range n {
				id := f.id(prefix)
				list = append(list, m{"id": id, "token": id, "capacity": fakeCapacity})
			}
			return list
		}
		return 200, m{"riders": many("rider", in.Riders), "restaurants": many("restaurant", in.Restaurants), "customers": many("customer", in.Customers)}
	})
	handle("GET /api/restaurants/{id}/menu", func(*http.Request, string, []byte) (int, any) {
		return 200, m{"items": []m{{"id": "dish", "name": "Dish", "price": 10.5}}}
	})
	handle("POST /api/orders", func(r *http.Request, user string, body []byte) (int, any) {
		key := user + r.Header.Get("Idempotency-Key")
		id := f.keys[key]
		if id == "" || f.bug == "duplicate" {
			var in struct {
				RestaurantID string `json:"restaurant_id"`
			}
			json.Unmarshal(body, &in)
			id = f.id("order")
			f.keys[key] = id
			f.orders[id] = &fakeOrder{id: id, customer: user, restaurant: in.RestaurantID, status: "PLACED"}
		}
		if !f.flaky[key] { // the first reply gets "lost", so the client must repeat it
			f.flaky[key] = true
			return 503, nil
		}
		return 201, m{"id": id, "status": "PLACED", "total": 10.5}
	})
	handle("GET /api/orders/{id}", func(r *http.Request, _ string, _ []byte) (int, any) {
		o := f.orders[r.PathValue("id")]
		if o == nil || f.bug == "lost" {
			return 404, nil
		}
		return 200, m{"id": o.id, "status": o.status, "total": 10.5}
	})
	handle("POST /api/payments/webhook", func(r *http.Request, _ string, body []byte) (int, any) {
		var t int64
		fmt.Sscanf(r.Header.Get("X-Signature"), "t=%d,", &t)
		at := time.Unix(t, 0)
		if f.bug != "forged" && (r.Header.Get("X-Signature") != sign("shh", at, body) || time.Since(at) > 5*time.Minute) {
			return 401, nil
		}
		var in struct {
			Data struct {
				OrderID string `json:"order_id"`
				Amount  float64
			}
		}
		json.Unmarshal(body, &in)
		if in.Data.Amount != 10.5 {
			return 422, nil
		}
		f.orders[in.Data.OrderID].paid = true
		return 200, nil
	})
	handle("POST /api/orders/{id}/status", func(r *http.Request, user string, body []byte) (int, any) {
		var in struct{ Status string }
		json.Unmarshal(body, &in)
		o := f.orders[r.PathValue("id")]
		before := map[string]string{"ACCEPTED": "PLACED", "READY": "ACCEPTED", "PICKED_UP": "READY", "DELIVERED": "PICKED_UP"}
		who := o.restaurant
		if in.Status == "PICKED_UP" || in.Status == "DELIVERED" {
			who = o.rider
		}
		if user != who {
			return 403, nil
		}
		if !o.paid || o.status != before[in.Status] {
			return 409, nil
		}
		o.status = in.Status
		return 200, nil
	})
	handle("POST /api/riders/{id}/location", func(r *http.Request, user string, body []byte) (int, any) {
		var p point
		json.Unmarshal(body, &p)
		f.at[user] = p
		return 200, nil
	})
	handle("GET /api/riders/{id}/offers", func(r *http.Request, user string, _ []byte) (int, any) {
		f.dispatch(user)
		list := []m{}
		for _, o := range f.offers {
			if o.rider == user && o.status == "PENDING" {
				list = append(list, m{"offer_id": o.id, "order_id": o.order})
			}
		}
		return 200, m{"offers": list}
	})
	handle("POST /api/riders/{id}/offers/{offer}/accept", func(r *http.Request, user string, _ []byte) (int, any) {
		i := slices.IndexFunc(f.offers, func(o *fakeOffer) bool { return o.id == r.PathValue("offer") })
		o := f.offers[i]
		late := o.status == "EXPIRED" || time.Now().After(o.expires)
		if o.status != "ACCEPTED" && late && f.bug != "late" {
			return 409, nil
		}
		if o.status == "PENDING" {
			o.status = "ACCEPTED"
			f.orders[o.order].rider = user
		}
		return 200, m{"offer_id": o.id, "order_id": o.order, "status": "ACCEPTED"}
	})
	mux.HandleFunc("GET /api/orders/{id}/track", func(w http.ResponseWriter, r *http.Request) {
		last := ""
		for r.Context().Err() == nil {
			f.mu.Lock()
			o := f.orders[r.PathValue("id")]
			breaks := last == "" && f.streams < 10 // the first 10 streams break, so those clients must reconnect
			if last == "" {
				f.streams++
			}
			status := o.status
			u := m{"order_id": o.id, "status": status, "rider": nil}
			if at, known := f.at[o.rider]; known {
				u["rider"] = m{"id": o.rider, "lat": at.Lat, "lng": at.Lng}
			}
			f.mu.Unlock()
			if data := string(toJSON(u)); data != last {
				fmt.Fprintf(w, "event: update\ndata: %s\n\n", data)
				w.(http.Flusher).Flush()
				last = data
			}
			if status == "DELIVERED" || breaks {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	return mux
}

func runAgainstFake(t *testing.T, bug string) (exit int, l *ledger, report string) {
	t.Helper()
	f := &fake{bug: bug, orders: map[string]*fakeOrder{}, keys: map[string]string{}, at: map[string]point{}, flaky: map[string]bool{}}
	server := httptest.NewServer(f.handler())
	defer server.Close()
	l, err := run(context.Background(), config{
		url: server.URL, secret: "shh", orders: 60, riders: 12, restaurants: 3, customers: 10, capacity: fakeCapacity, track: 5,
		over: 300 * time.Millisecond, cook: 10 * time.Millisecond, trip: 80 * time.Millisecond, drain: 6 * time.Second,
		offerTTL: fakeTTL, pingEvery: 30 * time.Millisecond, pollEvery: 10 * time.Millisecond, ignore: 0.2, seed: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	exit = l.report(&out)
	return exit, l, out.String()
}

func TestHealthyServerPasses(t *testing.T) {
	t.Parallel()
	exit, l, report := runAgainstFake(t, "")
	t.Log(report)
	if exit != 0 {
		t.Fatal("a healthy server must pass")
	}
	for _, tried := range []string{"orders sent twice", "accepts sent twice", "repeated webhooks", "forged webhooks", "offers ignored", "late accepts tried"} {
		if l.counts[tried] == 0 {
			t.Errorf("the run never tried: %s", tried)
		}
	}
	for _, timed := range []string{"ping", "place order", "accept", "READY to offer", "ping to customer"} {
		if len(l.times[timed]) == 0 {
			t.Errorf("nothing measured for: %s", timed)
		}
	}
	// 5 of the 10 customers follow 6 orders each, and 10 streams break once.
	if broke, saw := l.counts["streams broken"], l.counts["streams that saw DELIVERED"]; broke != 10 || saw != 30 {
		t.Errorf("%d streams broke and %d saw DELIVERED, want 10 and 30", broke, saw)
	}
}

func TestBrokenServersAreCaught(t *testing.T) {
	for bug, rule := range map[string]string{
		"double": ruleDouble, "capacity": ruleCapacity, "duplicate": ruleDuplicate,
		"late": ruleLate, "forged": ruleForged, "lost": ruleLost,
	} {
		t.Run(bug, func(t *testing.T) {
			t.Parallel()
			exit, l, report := runAgainstFake(t, bug)
			if exit != 1 || len(l.broken[rule]) == 0 {
				t.Errorf("exit code %d, and %q was not reported:\n%s", exit, rule, report)
			}
		})
	}
}

// The checks must run on the real tables: clean at first, then with damage that
// the database's own rules don't prevent.
func TestDatabaseChecks(t *testing.T) {
	k := testkit.New(t, "simulate", 11)
	k.Exec(`TRUNCATE users CASCADE`) // with -count, the damage of the previous round is still there
	customer := k.Customer()
	restaurant := k.Restaurant(eta.Point(testkit.Center))
	rider := k.Rider(2)
	order := k.Order(customer, restaurant, "READY")
	k.Exec(`INSERT INTO offers (order_id, rider_id, status, offered_at, expires_at)
		VALUES ($1, $2, 'PENDING', now(), now() + interval '30 seconds')`, order, rider)
	k.Exec(`UPDATE riders SET slots_in_use = 1 WHERE id = $1`, rider)

	c := &city{ledger: newLedger(1)}
	c.actors.Customers = []actor{{ID: customer}}
	c.ledger.placed(order, actor{ID: customer}, point{})
	check := func() {
		t.Helper()
		if err := checkDatabase(t.Context(), k.Pool.Config().ConnString(), c); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if len(c.ledger.broken) != 0 || c.ledger.dbTimes == "" {
		t.Fatalf("clean tables: broken %v, times %q", c.ledger.broken, c.ledger.dbTimes)
	}

	k.Exec(`UPDATE riders SET slots_in_use = 0 WHERE id = $1`, rider)
	k.Order(customer, restaurant, "READY") // unknown to us, and in no line
	k.Exec(`UPDATE offers SET status = 'ACCEPTED', closed_at = expires_at + interval '5 seconds'`)
	check()
	for _, rule := range []string{ruleSlots, ruleLost, ruleDuplicate, ruleLate, ruleDouble} {
		if len(c.ledger.broken[rule]) == 0 {
			t.Errorf("not reported: %s", rule)
		}
	}
}
