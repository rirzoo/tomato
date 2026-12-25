package tracking

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/live"
	"github.com/rirzoo/tomato/internal/locations"
	"github.com/rirzoo/tomato/internal/testkit"
)

type world struct {
	*testkit.Kit
	hub             *Hub
	store           *locations.Store
	server          *httptest.Server
	stop            context.CancelFunc // shuts the hub down
	customer, order string
}

// setup starts a hub and one READY order. Its timer is set to a minute, so
// anything that arrives quickly arrived because of a nudge.
func setup(t *testing.T, rdb *redis.Client, change func(*Hub)) *world {
	w := &world{Kit: testkit.New(t, "tracking", 7)}
	if rdb == nil {
		rdb = w.RDB
	}
	w.store = locations.NewStore(w.Pool, rdb)
	w.hub = New(w.Pool, rdb, w.store)
	w.hub.refresh = time.Minute
	if change != nil {
		change(w.hub)
	}
	w.server = w.Server(func(api huma.API) { Register(api, w.hub) })

	ctx, cancel := context.WithCancel(context.Background())
	w.stop = cancel
	go w.hub.Run(ctx)
	// Runs before the server closes, which would otherwise wait for streams.
	t.Cleanup(func() { cancel(); <-w.hub.stopped })
	if rdb == w.RDB {
		eventually(t, "subscribed", w.hub.connected.Load)
	}
	w.customer = w.Customer()
	w.order = w.Order(w.customer, w.Restaurant(testkit.Center), "READY")
	return w
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// watching is one customer's open stream.
type watching struct {
	t      *testing.T
	header http.Header
	lines  chan string // closed when the server ends the stream
	leave  func()

	lastID, retry string // as sent by the server, up to the last update read
}

func (w *world) watch(t *testing.T, headers ...string) *watching {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", w.server.URL+"/api/orders/"+w.order+"/track", nil)
	req.Header.Set("Authorization", "Bearer "+w.Token(w.customer, auth.Customer))
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}
	s := &watching{t: t, header: res.Header, lines: make(chan string, 1000), leave: cancel}
	go func() {
		defer close(s.lines)
		defer res.Body.Close()
		for scan := bufio.NewScanner(res.Body); scan.Scan(); {
			s.lines <- scan.Text()
		}
	}()
	return s
}

// next returns the next update, and fails if none comes in time.
func (s *watching) next(within time.Duration) update {
	s.t.Helper()
	timeout := time.After(within)
	for {
		select {
		case line, open := <-s.lines:
			if !open {
				s.t.Fatal("the stream ended early")
			}
			if id, ok := strings.CutPrefix(line, "id: "); ok {
				s.lastID = id
			}
			if retry, ok := strings.CutPrefix(line, "retry: "); ok {
				s.retry = retry
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var u update
				if err := json.Unmarshal([]byte(data), &u); err != nil {
					s.t.Fatal(err)
				}
				return u
			}
		case <-timeout:
			s.t.Fatalf("no update within %v", within)
		}
	}
}

// until skips updates until one fits. A repeated read may send an extra update
// first, because the ETA of a rider who stands still moves with the clock.
func (s *watching) until(within time.Duration, fits func(update) bool) update {
	s.t.Helper()
	end := time.Now().Add(within)
	for {
		if u := s.next(time.Until(end)); fits(u) {
			return u
		}
	}
}

func hasStatus(status string) func(update) bool {
	return func(u update) bool { return u.Status == status }
}

// riderAt fits when this rider is within 10 metres of p.
func riderAt(id string, p eta.Point) func(update) bool {
	return func(u update) bool {
		return u.Rider != nil && u.Rider.ID == id && eta.DistanceKm(eta.Point{Lat: u.Rider.Lat, Lng: u.Rider.Lng}, p) < 0.01
	}
}

func (s *watching) mustEnd() {
	s.t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case line, open := <-s.lines:
			if !open {
				return
			}
			if strings.HasPrefix(line, "data:") {
				s.t.Fatalf("unexpected update: %s", line)
			}
		case <-timeout:
			s.t.Fatal("the stream is still open")
		}
	}
}

func (w *world) ping(rider string, p eta.Point) {
	w.T.Helper()
	if err := w.store.Save(context.Background(), rider, p); err != nil {
		w.T.Fatal(err)
	}
}

func (w *world) changed() { live.OrderChanged(context.Background(), w.RDB, w.order) }

func (w *world) assign(rider string) {
	w.T.Helper()
	w.Exec(`UPDATE orders SET rider_id = $2 WHERE id = $1`, w.order, rider)
}

func south(km float64) eta.Point {
	return eta.Point{Lat: testkit.Center.Lat - km/111.195, Lng: testkit.Center.Lng}
}

func TestFollowsAnOrder(t *testing.T) {
	w := setup(t, nil, nil)
	s := w.watch(t)
	for name, want := range map[string]string{
		"Content-Type": "text/event-stream", "Cache-Control": "no-cache", "X-Accel-Buffering": "no",
	} {
		if got := s.header.Get(name); got != want {
			t.Errorf("%s is %q", name, got)
		}
	}
	first := s.next(time.Second)
	if first.OrderID != w.order || first.Status != "READY" || first.Rider != nil ||
		first.ETA == nil || first.ETAMinutes == nil || first.PromisedAt == nil || first.Late {
		t.Fatalf("first update: %+v", first)
	}

	// A rider accepts. The stream must start following that rider.
	rider := w.Rider(2)
	w.ping(rider, south(5))
	w.assign(rider)
	w.changed()
	far := s.until(time.Second, riderAt(rider, south(5)))

	// The rider moves 4 km closer, which is worth 15.6 minutes.
	w.ping(rider, south(1))
	near := s.until(time.Second, riderAt(rider, south(1)))
	if gain := far.ETA.Sub(*near.ETA); gain < 14*time.Minute || gain > 17*time.Minute {
		t.Errorf("ETA improved by %v", gain)
	}
	if *near.ETAMinutes >= *far.ETAMinutes {
		t.Errorf("eta_minutes went from %d to %d", *far.ETAMinutes, *near.ETAMinutes)
	}

	w.Exec(`UPDATE orders SET status = 'PICKED_UP' WHERE id = $1`, w.order)
	w.changed()
	s.until(time.Second, hasStatus("PICKED_UP"))

	w.Exec(`UPDATE orders SET status = 'DELIVERED' WHERE id = $1`, w.order)
	w.changed()
	if u := s.until(time.Second, hasStatus("DELIVERED")); u.ETA != nil || u.ETAMinutes != nil || u.Rider != nil {
		t.Errorf("after delivery: %+v", u)
	}
	s.mustEnd()

	// Watching a finished order gives its final state and ends.
	s = w.watch(t)
	if u := s.next(time.Second); u.Status != "DELIVERED" {
		t.Errorf("finished order: %+v", u)
	}
	s.mustEnd()
}

// step changes the order as the API does: status and timeline together.
func (w *world) step(status string) {
	w.T.Helper()
	w.Exec(`WITH moved AS (UPDATE orders SET status = $2 WHERE id = $1)
		INSERT INTO order_events (order_id, type) VALUES ($1, $2)`, w.order, status)
}

func (s *watching) wantStatuses(want ...string) {
	s.t.Helper()
	for _, status := range want {
		if u := s.next(time.Second); u.Status != status {
			s.t.Fatalf("want %s, got %s", status, u.Status)
		}
	}
}

// Two changes before the stream gets to read: the customer must see both.
func TestNoStatusIsSkipped(t *testing.T) {
	w := setup(t, nil, nil)
	w.assign(w.Rider(1))
	s := w.watch(t)
	s.wantStatuses("READY")
	w.step("PICKED_UP")
	w.step("DELIVERED")
	w.changed()
	s.wantStatuses("PICKED_UP", "DELIVERED")
	s.mustEnd()
}

func TestReconnectingContinues(t *testing.T) {
	w := setup(t, nil, nil)
	w.assign(w.Rider(1))
	w.step("ACCEPTED")
	w.step("READY")
	s := w.watch(t) // a new client starts from now
	s.wantStatuses("READY")
	id := s.lastID
	if id == "" || s.retry == "" {
		t.Fatalf("id %q, retry %q", id, s.retry)
	}
	s.leave()

	w.step("PICKED_UP")
	w.step("DELIVERED")
	s = w.watch(t, "Last-Event-ID", id)
	s.wantStatuses("PICKED_UP", "DELIVERED")
	s.mustEnd()

	for _, bad := range []string{"", "abc", "-1", "999999999999"} {
		s = w.watch(t, "Last-Event-ID", bad)
		s.wantStatuses("DELIVERED")
		s.mustEnd()
	}
}

func TestCancelledOrderEndsTheStream(t *testing.T) {
	w := setup(t, nil, nil)
	s := w.watch(t)
	s.next(time.Second)
	w.Exec(`UPDATE orders SET status = 'CANCELLED' WHERE id = $1`, w.order)
	w.changed()
	s.until(time.Second, hasStatus("CANCELLED"))
	s.mustEnd()
}

func TestChangingRider(t *testing.T) {
	w := setup(t, nil, nil)
	old, replacement := w.Rider(1), w.Rider(1)
	w.ping(old, south(1))
	w.ping(replacement, south(2))
	w.assign(old)
	s := w.watch(t)
	s.until(time.Second, riderAt(old, south(1)))
	w.assign(replacement)
	w.changed()
	s.until(time.Second, riderAt(replacement, south(2)))
	eventually(t, "old rider forgotten", func() bool {
		w.hub.mu.Lock()
		defer w.hub.mu.Unlock()
		return w.hub.watchers["rider:"+old] == nil && len(w.hub.watchers["rider:"+replacement]) == 1
	})
	w.ping(replacement, south(1))
	s.until(time.Second, riderAt(replacement, south(1)))
}

func TestWhoMayWatch(t *testing.T) {
	w := setup(t, nil, nil)
	path := "/api/orders/" + w.order + "/track"
	rider := w.Rider(1)
	w.assign(rider)
	for _, c := range []struct {
		name, path, token string
		want              int
	}{
		{"no token", path, "", 401},
		{"another customer", path, w.Token(w.Customer(), auth.Customer), 403},
		{"even the assigned rider", path, w.Token(rider, auth.Rider), 403},
		{"restaurant", path, w.Token(w.Customer(), auth.Restaurant), 403},
		{"unknown order", "/api/orders/00000000-0000-4000-8000-000000000000/track", w.Token(w.customer, auth.Customer), 404},
		{"bad ID", "/api/orders/7/track", w.Token(w.customer, auth.Customer), 422},
	} {
		status, body := w.Call(w.server, "GET", c.path, c.token, nil)
		if status != c.want || body["error"] == nil {
			t.Errorf("%s: %d %v, want %d", c.name, status, body, c.want)
		}
	}

	// The order is delivered so that the admin's stream ends by itself.
	w.Exec(`UPDATE orders SET status = 'DELIVERED' WHERE id = $1`, w.order)
	if status, _ := w.Call(w.server, "GET", path, w.Token(w.Admin(), auth.Admin), nil); status != 200 {
		t.Errorf("admin: %d", status)
	}
}

func TestUppercaseIDStillGetsNudges(t *testing.T) {
	w := setup(t, nil, nil)
	w.order = strings.ToUpper(w.order)
	s := w.watch(t)
	s.next(time.Second)
	w.Exec(`UPDATE orders SET status = 'CANCELLED' WHERE id = $1`, w.order)
	live.OrderChanged(context.Background(), w.RDB, strings.ToLower(w.order))
	s.until(time.Second, hasStatus("CANCELLED"))
}

func TestWithoutRedis(t *testing.T) {
	dead := db.OpenRedis("127.0.0.1:1", 0)
	defer dead.Close()
	w := setup(t, dead, func(h *Hub) { h.refreshDown = 100 * time.Millisecond })
	rider := w.Rider(1)
	w.assign(rider)
	s := w.watch(t)
	s.next(2 * time.Second)

	w.ping(rider, south(1)) // saved in Postgres
	s.until(2*time.Second, riderAt(rider, south(1)))
	w.Exec(`UPDATE orders SET status = 'CANCELLED' WHERE id = $1`, w.order)
	s.until(2*time.Second, hasStatus("CANCELLED"))
	s.mustEnd()
}

func TestSubscribesAgain(t *testing.T) {
	w := setup(t, nil, func(h *Hub) { h.retry = 300 * time.Millisecond })
	s := w.watch(t)
	s.next(time.Second)

	// Cut only this package's subscription (Redis database 7).
	ctx := context.Background()
	list, err := w.RDB.Do(ctx, "client", "list", "type", "pubsub").Text()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(list, "\n") {
		if strings.Contains(line, " db=7 ") {
			id := strings.TrimPrefix(strings.Fields(line)[0], "id=")
			if err := w.RDB.Do(ctx, "client", "kill", "id", id).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	eventually(t, "noticed the loss", func() bool { return !w.hub.connected.Load() })

	// This change's message is lost, but subscribing again re-reads everything.
	w.Exec(`UPDATE orders SET status = 'CANCELLED' WHERE id = $1`, w.order)
	w.changed()
	s.until(2*time.Second, hasStatus("CANCELLED"))
	eventually(t, "subscribed again", w.hub.connected.Load)
}

func TestHeartbeat(t *testing.T) {
	w := setup(t, nil, func(h *Hub) { h.heartbeat = 50 * time.Millisecond })
	s := w.watch(t)
	timeout := time.After(2 * time.Second)
	for {
		select {
		case line := <-s.lines:
			if line == ": ping" {
				return
			}
		case <-timeout:
			t.Fatal("no heartbeat")
		}
	}
}

func TestSameStateIsSentOnce(t *testing.T) {
	w := setup(t, nil, nil)
	// Food still cooking: the ETA is a fixed time, so nothing changes.
	w.Exec(`UPDATE orders SET status = 'ACCEPTED', ready_at = NULL WHERE id = $1`, w.order)
	s := w.watch(t)
	s.next(time.Second)
	for range 5 {
		w.changed()
		time.Sleep(20 * time.Millisecond)
	}
	for len(s.lines) > 0 {
		if line := <-s.lines; line != "" {
			t.Errorf("sent again: %s", line)
		}
	}
}

func TestManyStreamsAndCleanup(t *testing.T) {
	w := setup(t, nil, nil)
	rider := w.Rider(1)
	w.ping(rider, south(3))
	w.assign(rider)

	streams := make([]*watching, 50)
	for i := range streams {
		streams[i] = w.watch(t)
		streams[i].next(2 * time.Second)
	}
	if w.hub.Open() != 50 {
		t.Errorf("%d open streams", w.hub.Open())
	}
	w.ping(rider, south(1))
	for _, s := range streams {
		s.until(time.Second, riderAt(rider, south(1)))
	}

	for _, s := range streams[1:] {
		s.leave()
	}
	eventually(t, "49 streams closed", func() bool { return w.hub.Open() == 1 })

	w.stop() // the server shuts down with one customer still watching
	streams[0].mustEnd()
	eventually(t, "no streams left", func() bool { return w.hub.Open() == 0 })
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	if len(w.hub.watchers) != 0 {
		t.Errorf("left behind: %v", w.hub.watchers)
	}
}
