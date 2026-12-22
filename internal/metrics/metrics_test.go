package metrics

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMiddleware(t *testing.T) {
	requests.Reset() // the counters are global, so with -count they would add up
	duration.Reset()
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/orders/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("GET /api/orders/{id}/track", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "event: update\n")
		w.(http.Flusher).Flush()
		<-release
		fmt.Fprint(w, "event: second\n")
		if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
			t.Error("deadlines don't work through the wrapper:", err)
		}
	})
	server := httptest.NewServer(Middleware(mux))
	defer server.Close()

	for _, id := range []string{"secret-id-1", "secret-id-2"} {
		res, err := http.Get(server.URL + "/api/orders/" + id)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}

	// The first event must arrive while the handler is still running.
	client := http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(server.URL + "/api/orders/secret-id-1/track")
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if err != nil || line != "event: update\n" {
		t.Fatalf("the event did not arrive before the handler ended: %q %v", line, err)
	}
	close(release)
	res.Body.Close()
	server.Close() // waits for the handlers, so everything is counted

	// The pool connects only when used, so this needs no database.
	pool, err := pgxpool.New(context.Background(), "postgres://nobody@127.0.0.1:1/none?pool_max_conns=7")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	reply := httptest.NewRecorder()
	handler(pool, func() int { return 3 }).ServeHTTP(reply, httptest.NewRequest("GET", "/metrics", nil))
	raw, _ := io.ReadAll(reply.Body)
	page := string(raw)

	for _, want := range []string{
		`http_requests_total{method="GET",route="/api/orders/{id}",status="4xx"} 2`,
		`http_requests_total{method="GET",route="/api/orders/{id}/track",status="2xx"} 1`,
		`http_request_duration_seconds_count{method="GET",route="/api/orders/{id}",status="4xx"} 2`,
		`dispatch_offers_total{result="late_accept"} 0`,
		"db_connections_max 7", "tracking_open_streams 3", "go_goroutines", "process_cpu_seconds_total",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("missing from /metrics: %s", want)
		}
	}
	for _, bad := range []string{"secret-id", `http_request_duration_seconds_count{method="GET",route="/api/orders/{id}/track"`} {
		if strings.Contains(page, bad) {
			t.Errorf("should not be in /metrics: %s", bad)
		}
	}
}
