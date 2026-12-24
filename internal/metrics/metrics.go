// Package metrics counts what the service does, for Prometheus to collect.
package metrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	requests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total", Help: "Finished HTTP requests.",
	}, []string{"method", "route", "status"})

	duration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "http_request_duration_seconds", Help: "Time to answer a request, without tracking streams.",
		Buckets: []float64{.005, .01, .025, .05, .075, .1, .15, .2, .3, .5, 1, 2.5, 5, 10},
	}, []string{"method", "route", "status"})

	// ReadyToOffer is the wait from an order being ready to its first offer.
	ReadyToOffer = promauto.NewHistogram(prometheus.HistogramOpts{
		Name: "dispatch_ready_to_offer_seconds", Help: "Wait from READY to the first offer.",
		Buckets: []float64{.025, .05, .1, .25, .5, 1, 2, 5, 10, 30, 60, 120, 300, 600, 1800, 3600},
	})

	// Offers counts by result: made, accepted, expired, released, late_accept.
	Offers = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "dispatch_offers_total", Help: "Offers, by what happened to them.",
	}, []string{"result"})

	// WaitingOrders is the length of the line. Every worker reports the same
	// line, so charts must use max, not sum.
	WaitingOrders = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "dispatch_waiting_orders", Help: "Ready orders waiting for a rider.",
	})

	// BrokenRules must always be 0. Every worker checks the same tables, so
	// charts must use max here too.
	BrokenRules = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dispatch_broken_rules", Help: "Rows that break a rule that must always hold.",
	}, []string{"rule"})
)

func init() {
	// Start every result at 0, so charts show "none yet" rather than "no data".
	for _, result := range []string{"made", "accepted", "expired", "released", "late_accept"} {
		Offers.WithLabelValues(result)
	}
}

// Middleware counts, times and logs requests. It must wrap the router directly: the
// router writes the matched pattern into the same request that we read here.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		finished := false
		defer func() { // also runs if the handler panics
			if !finished {
				rec.status = http.StatusInternalServerError
			}
			method, route := methodLabel(r.Method), routeLabel(r.Pattern)
			status := fmt.Sprintf("%dxx", rec.status/100)
			requests.WithLabelValues(method, route, status).Inc()
			// One line per request, also if the client left early or we crashed.
			if rec.status >= 400 || !routine[r.Pattern] {
				slog.Info("request", "method", method, "path", r.URL.Path, "status", rec.status,
					"ms", time.Since(start).Milliseconds())
			}
			// A tracking stream stays open for as long as the customer watches.
			// That isn't slowness, so it would only spoil the timings.
			if !strings.HasSuffix(route, "/track") {
				duration.WithLabelValues(method, route, status).Observe(time.Since(start).Seconds())
			}
		}()
		next.ServeHTTP(rec, r)
		finished = true
	})
}

// routine requests repeat every few seconds and would bury the rest of the log,
// so only their failures are logged.
var routine = map[string]bool{
	"GET /health":                    true,
	"GET /api/riders/{id}/offers":    true,
	"POST /api/riders/{id}/location": true,
}

// routeLabel turns the pattern "GET /api/orders/{id}" into "/api/orders/{id}".
// Using the real path would create a new series for every order ID.
func routeLabel(pattern string) string {
	if _, path, found := strings.Cut(pattern, " "); found {
		return path
	}
	if pattern == "" {
		return "unmatched"
	}
	return pattern
}

// methodLabel keeps made-up methods from creating endless series too.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
		return method
	}
	return "OTHER"
}

// recorder remembers the status code that the handler sends.
type recorder struct {
	http.ResponseWriter
	status int
	sent   bool
}

func (r *recorder) WriteHeader(status int) {
	if !r.sent && status >= 200 { // 1xx replies come before the real one
		r.status, r.sent = status, true
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.sent = true // writing without a status means 200
	return r.ResponseWriter.Write(b)
}

// Flush and Unwrap let live tracking push each event out at once and change
// its deadlines, as if this wrapper weren't there.
func (r *recorder) Flush() { http.NewResponseController(r.ResponseWriter).Flush() }

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Serve answers /metrics on its own address until ctx is done. The address is
// separate so that Caddy never exposes it. openStreams may be nil.
func Serve(ctx context.Context, addr string, pool *pgxpool.Pool, openStreams func() int) error {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", handler(pool, openStreams))
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	stop := context.AfterFunc(ctx, func() { server.Close() })
	defer stop()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// handler adds numbers that are read at the moment Prometheus asks. The default
// registry already holds the counters above and Go's own memory and CPU numbers.
func handler(pool *pgxpool.Pool, openStreams func() int) http.Handler {
	live := prometheus.NewRegistry()
	gauge := func(name, help string, read func() float64) {
		live.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, read))
	}
	gauge("db_connections_in_use", "Database connections busy right now.",
		func() float64 { return float64(pool.Stat().AcquiredConns()) })
	gauge("db_connections_max", "Most database connections this process may open.",
		func() float64 { return float64(pool.Stat().MaxConns()) })
	if openStreams != nil {
		gauge("tracking_open_streams", "Customers watching an order right now.",
			func() float64 { return float64(openStreams()) })
	}
	return promhttp.HandlerFor(prometheus.Gatherers{prometheus.DefaultGatherer, live}, promhttp.HandlerOpts{})
}
