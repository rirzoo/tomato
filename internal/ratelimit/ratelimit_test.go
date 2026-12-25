package ratelimit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/ratelimit"
	"github.com/rirzoo/tomato/internal/testkit"
)

type empty struct{}

// server has one endpoint of each kind: with a login, the login itself, and open.
func server(k *testkit.Kit, rdb *redis.Client, perUser, perLogin int, window time.Duration) *httptest.Server {
	return k.Server(func(api huma.API) {
		api.UseMiddleware(ratelimit.Middleware(api, rdb, perUser, perLogin, window))
		ok := func(context.Context, *empty) (*empty, error) { return nil, nil }
		huma.Register(api, auth.Only(huma.Operation{OperationID: "me", Method: "GET", Path: "/me"}), ok)
		huma.Register(api, huma.Operation{OperationID: "login", Method: "POST", Path: "/login"}, ok)
		huma.Register(api, huma.Operation{OperationID: "webhook", Method: "POST", Path: "/webhook"}, ok)
	})
}

// send repeats a request and returns how many got through.
func send(k *testkit.Kit, s *httptest.Server, times int, method, path, token string, headers ...string) int {
	passed := 0
	for range times {
		if status, _ := k.Call(s, method, path, token, nil, headers...); status == http.StatusNoContent {
			passed++
		}
	}
	return passed
}

// nextWindow waits for a fresh window, so a test's requests all fall in one.
func nextWindow(window time.Duration) {
	time.Sleep(window - time.Duration(time.Now().UnixNano()%int64(window)) + 5*time.Millisecond)
}

func TestLimitPerUser(t *testing.T) {
	k := testkit.New(t, "ratelimit", 5)
	const window = 2 * time.Second
	s := server(k, k.RDB, 3, 100, window)
	greedy, other := k.Token(k.Customer(), auth.Customer), k.Token(k.Customer(), auth.Customer)

	nextWindow(window)
	if n := send(k, s, 6, "GET", "/me", greedy); n != 3 {
		t.Errorf("want 3 of 6 through, got %d", n)
	}
	if n := send(k, s, 3, "GET", "/me", other); n != 3 {
		t.Errorf("another user was limited too: %d of 3 through", n)
	}

	status, reply := k.Call(s, "GET", "/me", greedy, nil)
	if e, _ := reply["error"].(map[string]any); status != 429 || e["code"] != "too_many_requests" {
		t.Errorf("want 429 too_many_requests, got %d %v", status, reply)
	}
	req, _ := http.NewRequest("GET", s.URL+"/me", nil)
	req.Header.Set("Authorization", "Bearer "+greedy)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if seconds, err := strconv.Atoi(res.Header.Get("Retry-After")); err != nil || seconds < 1 || seconds > 2 {
		t.Errorf("Retry-After: want 1 or 2, got %q", res.Header.Get("Retry-After"))
	}

	nextWindow(window)
	if n := send(k, s, 3, "GET", "/me", greedy); n != 3 {
		t.Errorf("a new window should start at zero: %d of 3 through", n)
	}
}

func TestLoginLimitPerAddress(t *testing.T) {
	k := testkit.New(t, "ratelimit", 5)
	const window = 2 * time.Second
	s := server(k, k.RDB, 100, 2, window)

	nextWindow(window)
	if n := send(k, s, 5, "POST", "/login", "", "X-Forwarded-For", "203.0.113.1"); n != 2 {
		t.Errorf("want 2 of 5 logins through, got %d", n)
	}
	if n := send(k, s, 2, "POST", "/login", "", "X-Forwarded-For", "203.0.113.2"); n != 2 {
		t.Errorf("another address was limited too: %d of 2 through", n)
	}
	if n := send(k, s, 10, "POST", "/webhook", "", "X-Forwarded-For", "203.0.113.1"); n != 10 {
		t.Errorf("the webhook has no limit, but only %d of 10 got through", n)
	}
}

func TestRedisDownLetsRequestsThrough(t *testing.T) {
	k := testkit.New(t, "ratelimit", 5)
	// An address that never answers, so every attempt costs the full timeout.
	down := db.OpenRedis("192.0.2.1:6379", 0)
	defer down.Close()
	s := server(k, down, 1, 1, time.Minute)
	token := k.Token(k.Customer(), auth.Customer)

	start := time.Now()
	if n := send(k, s, 20, "GET", "/me", token); n != 20 {
		t.Errorf("want all 20 through, got %d", n)
	}
	// Trying Redis every time would take 20 x 300 ms = 6 s.
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("requests were slowed down: 20 took %s", took)
	}
}
