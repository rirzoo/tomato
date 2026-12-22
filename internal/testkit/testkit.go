// Package testkit gives tests a real Postgres and Redis, plus ready-made users
// and orders. Start both with: docker compose -f compose.test.yaml up -d --wait
package testkit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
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

const Secret = "test-secret-that-is-at-least-32-characters"

// Center is where test restaurants are. Tests that run dispatch should put
// their restaurants and riders in a spot of their own.
var Center = eta.Point{Lat: 12.9716, Lng: 77.5946}

type Kit struct {
	T    *testing.T
	Pool *pgxpool.Pool
	RDB  *redis.Client
}

var (
	once   sync.Once
	pool   *pgxpool.Pool
	setErr error
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// New creates an empty database named after the package, once per test run.
// Packages run at the same time, so each also passes its own Redis number:
// dispatch 1, orders 2, actors 3, payments 4, ratelimit 5, locations 6,
// tracking 7, support 8, db 9, auth 10, simulate 11, progress 12.
func New(t *testing.T, name string, redisNumber int) *Kit {
	t.Helper()
	ctx := context.Background()
	base := env("TEST_DATABASE_URL", "postgres://tomato:tomato@127.0.0.1:55432/")
	rdb := db.OpenRedis(env("TEST_REDIS_ADDR", "127.0.0.1:56379"), redisNumber)
	t.Cleanup(func() { rdb.Close() })
	once.Do(func() {
		var admin *pgx.Conn
		if admin, setErr = pgx.Connect(ctx, base+"postgres"); setErr != nil {
			return
		}
		defer admin.Close(ctx)
		if _, setErr = admin.Exec(ctx, `DROP DATABASE IF EXISTS test_`+name+` WITH (FORCE)`); setErr != nil {
			return
		}
		if _, setErr = admin.Exec(ctx, `CREATE DATABASE test_`+name); setErr != nil {
			return
		}
		if pool, setErr = db.Open(ctx, base+"test_"+name, 20); setErr != nil {
			return
		}
		if setErr = db.Migrate(ctx, pool); setErr != nil {
			return
		}
		setErr = rdb.FlushDB(ctx).Err()
	})
	if setErr != nil {
		t.Fatalf("tests need Postgres and Redis (docker compose -f compose.test.yaml up -d --wait): %v", setErr)
	}
	return &Kit{T: t, Pool: pool, RDB: rdb}
}

func (k *Kit) user(role string) string {
	k.T.Helper()
	var id string
	k.Scan(&id, `INSERT INTO users (email, role, name, home_lat, home_lng)
		VALUES (gen_random_uuid() || '@test', $1, 'Test ' || $1, $2, $3) RETURNING id::text`,
		role, Center.Lat+0.02, Center.Lng)
	return id
}

func (k *Kit) Customer() string { return k.user(auth.Customer) }
func (k *Kit) Admin() string    { return k.user(auth.Admin) }

func (k *Kit) Rider(capacity int) string {
	id := k.user(auth.Rider)
	k.Exec(`INSERT INTO riders (id, capacity) VALUES ($1, $2)`, id, capacity)
	return id
}

func (k *Kit) Restaurant(at eta.Point) string {
	id := k.user(auth.Restaurant)
	k.Exec(`INSERT INTO restaurants (id, lat, lng) VALUES ($1, $2, $3)`, id, at.Lat, at.Lng)
	return id
}

func (k *Kit) MenuItem(restaurantID string, price float64) string {
	var id string
	k.Scan(&id, `INSERT INTO menu_items (restaurant_id, name, price) VALUES ($1, 'Test dish', $2) RETURNING id::text`,
		restaurantID, price)
	return id
}

// Order inserts an order for 100 rupees directly in a status: PLACED (unpaid),
// ACCEPTED or READY (both paid). It does not queue READY orders for dispatch.
func (k *Kit) Order(customerID, restaurantID, status string) string {
	k.T.Helper()
	var id string
	k.Scan(&id, `
		INSERT INTO orders (customer_id, restaurant_id, status, items, total, dropoff_lat, dropoff_lng, request_hash,
		                    paid_at, promised_at, ready_at)
		VALUES ($1, $2, $3, '[{"name":"Test dish","price":100,"quantity":1}]', 100, $4, $5, '',
		        CASE WHEN $3 <> 'PLACED' THEN now() END, CASE WHEN $3 <> 'PLACED' THEN now() + interval '40 min' END,
		        CASE WHEN $3 = 'READY' THEN now() END)
		RETURNING id::text`, customerID, restaurantID, status, Center.Lat+0.02, Center.Lng)
	return id
}

func (k *Kit) Exec(sql string, args ...any) {
	k.T.Helper()
	if _, err := k.Pool.Exec(context.Background(), sql, args...); err != nil {
		k.T.Fatal(err)
	}
}

// Scan reads one value.
func (k *Kit) Scan(dest any, sql string, args ...any) {
	k.T.Helper()
	if err := k.Pool.QueryRow(context.Background(), sql, args...).Scan(dest); err != nil {
		k.T.Fatal(err)
	}
}

func (k *Kit) Token(userID, role string) string {
	token, err := auth.NewToken(Secret, auth.User{ID: userID, Role: role})
	if err != nil {
		k.T.Fatal(err)
	}
	return token
}

// Server starts a real HTTP server with the endpoints that register adds.
func (k *Kit) Server(register func(huma.API)) *httptest.Server {
	mux, api := web.New()
	api.UseMiddleware(auth.Middleware(api, Secret))
	register(api)
	server := httptest.NewServer(mux)
	k.T.Cleanup(server.Close)
	return server
}

// Call sends a request and returns the status code and decoded JSON reply.
// body may be nil, a string (sent as is) or anything JSON can encode.
func (k *Kit) Call(server *httptest.Server, method, path, token string, body any, headers ...string) (int, map[string]any) {
	k.T.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			k.T.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, server.URL+path, reader)
	if err != nil {
		k.T.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	client := http.Client{Timeout: 15 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		k.T.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}
