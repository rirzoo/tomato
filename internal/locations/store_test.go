package locations

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/testkit"
)

var (
	ctx  = context.Background()
	here = testkit.Center
)

func north(km float64) eta.Point { return eta.Point{Lat: here.Lat + km/111.195, Lng: here.Lng} }

func setup(t *testing.T) (*testkit.Kit, *Store) {
	k := testkit.New(t, "locations", 6)
	if err := k.RDB.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	k.Exec(`DELETE FROM rider_positions`)
	return k, NewStore(k.Pool, k.RDB)
}

// withoutRedis is an API copy that can't reach Redis: nothing listens on port 1.
func withoutRedis(t *testing.T, k *testkit.Kit) *Store {
	rdb := db.OpenRedis("127.0.0.1:1", 0)
	t.Cleanup(func() { rdb.Close() })
	return NewStore(k.Pool, rdb)
}

func save(t *testing.T, s *Store, rider string, p eta.Point) {
	t.Helper()
	if err := s.Save(ctx, rider, p); err != nil {
		t.Fatal(err)
	}
}

// age makes a rider's last ping in Redis look older.
func age(t *testing.T, k *testkit.Kit, rider string, by time.Duration) {
	t.Helper()
	score := float64(time.Now().Add(-by).UnixMilli())
	if err := k.RDB.ZAdd(ctx, seenKey, redis.Z{Score: score, Member: rider}).Err(); err != nil {
		t.Fatal(err)
	}
}

func nearest(t *testing.T, s *Store, km float64) []string {
	t.Helper()
	near, err := s.Nearest(ctx, s.pool, here, km)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, n := range near {
		ids = append(ids, n.RiderID)
	}
	return ids
}

func last(t *testing.T, s *Store, rider string) Position {
	t.Helper()
	found, err := s.Last(ctx, s.pool, rider)
	if err != nil {
		t.Fatal(err)
	}
	return found[rider]
}

// at allows for the metre or so that Redis rounds off.
func at(p Position, want eta.Point) bool {
	return p.RiderID != "" && eta.DistanceKm(p.Point, want) < 0.002
}

func TestSaveOverwrites(t *testing.T) {
	k, s := setup(t)
	rider := k.Rider(2)
	for km := range 5 {
		save(t, s, rider, north(float64(km)))
	}
	if n := k.RDB.ZCard(ctx, geoKey).Val(); n != 1 {
		t.Errorf("%d positions stored for one rider", n)
	}
	if p := last(t, s, rider); !at(p, north(4)) || time.Since(p.SeenAt) > 5*time.Second {
		t.Errorf("last position is %+v", p)
	}
	var rows int
	k.Scan(&rows, `SELECT count(*) FROM rider_positions`)
	if rows != 0 {
		t.Errorf("%d rows written to Postgres while Redis works", rows)
	}
}

func TestNearest(t *testing.T) {
	k, s := setup(t)
	far, close, middle, silent := k.Rider(1), k.Rider(1), k.Rider(1), k.Rider(1)
	save(t, s, far, north(5))
	save(t, s, close, north(-0.5))
	save(t, s, middle, north(2))
	save(t, s, silent, north(0.1))
	age(t, k, silent, 61*time.Second)
	age(t, k, middle, 55*time.Second) // quiet, but not yet offline

	if got := nearest(t, s, 3); !slices.Equal(got, []string{close, middle}) {
		t.Errorf("within 3 km: %v", got)
	}
	if got := nearest(t, s, 10); !slices.Equal(got, []string{close, middle, far}) {
		t.Errorf("within 10 km: %v", got)
	}
	if got := nearest(t, s, 0.2); len(got) != 0 {
		t.Errorf("only the silent rider is within 200 m, got %v", got)
	}
	online, err := s.Online(ctx, s.pool)
	if err != nil || len(online) != 3 || online[silent].RiderID != "" {
		t.Errorf("online: %v, %v", online, err)
	}
	if p := last(t, s, silent); !at(p, north(0.1)) {
		t.Error("Last should still know where a silent rider was")
	}
}

func TestRedisUnreachable(t *testing.T) {
	k, _ := setup(t)
	s := withoutRedis(t, k)
	close, far, silent := k.Rider(1), k.Rider(1), k.Rider(1)
	save(t, s, far, north(9))
	save(t, s, far, north(2))
	save(t, s, close, north(1))
	save(t, s, silent, north(0.5))
	k.Exec(`UPDATE rider_positions SET seen_at = now() - interval '61 seconds' WHERE rider_id = $1`, silent)

	var rows int
	k.Scan(&rows, `SELECT count(*) FROM rider_positions`)
	if rows != 3 {
		t.Errorf("%d backup rows, want one per rider", rows)
	}
	if got := nearest(t, s, 3); !slices.Equal(got, []string{close, far}) {
		t.Errorf("nearest: %v", got)
	}
	if online, err := s.Online(ctx, s.pool); err != nil || len(online) != 2 {
		t.Errorf("online: %v, %v", online, err)
	}
	if p := last(t, s, far); !at(p, north(2)) {
		t.Errorf("last: %+v", p)
	}
	// After one failure Redis is skipped for a second, so this must be quick.
	start := time.Now()
	for range 20 {
		save(t, s, close, north(1))
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("20 saves took %v", took)
	}
}

func TestOneCopyLosesRedis(t *testing.T) {
	k, good := setup(t)
	broken := withoutRedis(t, k)
	a, b := k.Rider(1), k.Rider(1)
	save(t, good, a, north(1))
	save(t, broken, b, north(2))

	if got := nearest(t, good, 3); !slices.Equal(got, []string{a, b}) {
		t.Errorf("the healthy copy sees %v, want both riders", got)
	}
	if got := nearest(t, broken, 3); !slices.Equal(got, []string{b}) {
		t.Errorf("the broken copy sees %v, want its own rider", got)
	}

	// The same rider reaches the other copy on the next ping. The newest wins.
	save(t, broken, a, north(2.5))
	if p := last(t, good, a); !at(p, north(2.5)) {
		t.Errorf("newest is in Postgres, got %+v", p)
	}
	if got := nearest(t, good, 3); !slices.Equal(got, []string{b, a}) {
		t.Errorf("order after moving: %v", got)
	}
	time.Sleep(2 * time.Millisecond) // Redis keeps milliseconds only
	save(t, good, a, north(0.5))
	if p := last(t, good, a); !at(p, north(0.5)) {
		t.Errorf("newest is in Redis, got %+v", p)
	}
}

// A rider's newer Redis position is out of range, so the Redis search doesn't
// return them. Their older backup position is in range and must not count.
func TestOldBackupPositionDoesNotCount(t *testing.T) {
	k, good := setup(t)
	rider := k.Rider(1)
	save(t, withoutRedis(t, k), rider, north(1))
	time.Sleep(2 * time.Millisecond)
	save(t, good, rider, north(8))
	if got := nearest(t, good, 3); len(got) != 0 {
		t.Errorf("rider is 8 km away but was found within 3 km")
	}
}

func TestSilent(t *testing.T) {
	k, s := setup(t)
	talking, quiet, unknown := k.Rider(1), k.Rider(1), k.Rider(1)
	if _, err := s.Silent(ctx, k.Pool, unknown); err == nil {
		t.Error("an empty Redis knows nothing, so Silent must fail")
	}
	save(t, s, talking, here)
	save(t, s, quiet, here)
	age(t, k, quiet, 61*time.Second)
	if _, err := s.Silent(ctx, k.Pool, quiet); err == nil {
		t.Error("Redis started seconds ago, so Silent must fail")
	}

	k.RDB.Set(ctx, sinceKey, time.Now().Add(-2*time.Minute).UnixMilli(), 0)
	got, err := s.Silent(ctx, k.Pool, talking, quiet, unknown)
	if err != nil || !slices.Equal(got, []string{quiet, unknown}) {
		t.Errorf("silent: %v, %v; want the quiet and the unknown rider", got, err)
	}
	if got, err := s.Silent(ctx, s.pool); err != nil || len(got) != 0 {
		t.Errorf("no riders asked: %v, %v", got, err)
	}

	broken := withoutRedis(t, k)
	save(t, broken, quiet, here) // pinged through a copy that lost Redis
	if got, err := s.Silent(ctx, k.Pool, quiet); err != nil || len(got) != 0 {
		t.Errorf("a ping in Postgres counts too: %v, %v", got, err)
	}
	if _, err := broken.Silent(ctx, k.Pool, quiet); err == nil {
		t.Error("Silent must fail while Redis is down")
	}
}

func TestLocationEndpoint(t *testing.T) {
	k, s := setup(t)
	server := k.Server(func(api huma.API) { Register(api, s) })
	rider, other := k.Rider(1), k.Rider(1)
	path, token := "/api/riders/"+rider+"/location", k.Token(rider, auth.Rider)

	status, body := k.Call(server, "POST", path, token, here)
	if status != http.StatusOK || body["ok"] != true || len(body) != 1 {
		t.Fatalf("got %d %v", status, body)
	}
	if p := last(t, s, rider); !at(p, here) {
		t.Errorf("saved %+v", p)
	}

	for _, c := range []struct {
		name, path, token string
		body              any
		want              int
	}{
		{"no token", path, "", here, 401},
		{"another rider", path, k.Token(other, auth.Rider), here, 403},
		{"customer", path, k.Token(k.Customer(), auth.Customer), here, 403},
		{"admin", path, k.Token(k.Admin(), auth.Admin), here, 403},
		{"bad ID", "/api/riders/7/location", token, here, 422},
		{"latitude too high", path, token, `{"lat": 85.1, "lng": 77}`, 422},
		{"longitude too low", path, token, `{"lat": 12, "lng": -180.1}`, 422},
		{"no longitude", path, token, `{"lat": 12}`, 422},
		{"null", path, token, `{"lat": null, "lng": 77}`, 422},
		{"text", path, token, `{"lat": "12", "lng": 77}`, 422},
		{"edge of the allowed range", path, token, `{"lat": -85, "lng": 180}`, 200},
	} {
		if status, body := k.Call(server, "POST", c.path, c.token, c.body); status != c.want {
			t.Errorf("%s: %d %v, want %d", c.name, status, body, c.want)
		}
	}
}

// A ping must not touch Postgres while Redis works. Closed connections prove it.
func TestPingNeedsNoPostgres(t *testing.T) {
	k, _ := setup(t)
	closed, err := db.Open(ctx, k.Pool.Config().ConnString(), 1)
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	s := NewStore(closed, k.RDB)
	server := k.Server(func(api huma.API) { Register(api, s) })
	rider := k.Rider(1)
	status, body := k.Call(server, "POST", "/api/riders/"+rider+"/location", k.Token(rider, auth.Rider), here)
	if status != http.StatusOK {
		t.Errorf("got %d %v", status, body)
	}
}
