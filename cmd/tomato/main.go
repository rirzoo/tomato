// Command tomato is the whole backend. One program, three ways to start it:
//
//	tomato migrate   create the tables and demo logins, then exit
//	tomato api       answer HTTP requests
//	tomato worker    find riders for ready orders
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/actors"
	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/config"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/demo"
	"github.com/rirzoo/tomato/internal/dispatch"
	"github.com/rirzoo/tomato/internal/locations"
	"github.com/rirzoo/tomato/internal/metrics"
	"github.com/rirzoo/tomato/internal/orders"
	"github.com/rirzoo/tomato/internal/payments"
	"github.com/rirzoo/tomato/internal/ratelimit"
	"github.com/rirzoo/tomato/internal/support"
	"github.com/rirzoo/tomato/internal/tracking"
	"github.com/rirzoo/tomato/internal/web"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) != 2 {
		return errors.New("usage: tomato api | worker | migrate")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// ctx ends when Docker asks us to stop, and everything below winds down.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		return err
	}
	defer pool.Close()
	rdb := db.OpenRedis(cfg.RedisAddr, 0)
	defer rdb.Close()

	slog.Info("starting", "mode", os.Args[1])
	switch os.Args[1] {
	case "api":
		return runAPI(ctx, cfg, pool, rdb)
	case "worker":
		return runWorker(ctx, cfg, pool, rdb)
	case "migrate":
		if err := db.Migrate(ctx, pool); err != nil {
			return err
		}
		return actors.SeedDemo(ctx, pool, cfg.DemoPassword)
	}
	return fmt.Errorf("unknown mode %q: use api, worker or migrate", os.Args[1])
}

func runWorker(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, rdb *redis.Client) error {
	go serveMetrics(ctx, cfg, pool, nil)
	dispatch.New(pool, rdb, locations.NewStore(pool, rdb), cfg).Run(ctx)
	return nil
}

func runAPI(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, rdb *redis.Client) error {
	store := locations.NewStore(pool, rdb)
	hub := tracking.New(pool, rdb, store)
	go hub.Run(ctx)
	go serveMetrics(ctx, cfg, pool, hub.Open)

	mux, api := web.New()
	// Every request passes these two checks first: who are you, and are you
	// sending too many requests?
	api.UseMiddleware(
		auth.Middleware(api, cfg.JWTSecret),
		ratelimit.Middleware(api, rdb, cfg.RateLimit, cfg.LoginRateLimit, cfg.RateWindow),
	)
	demo.Register(mux)
	web.RegisterHealth(api, pool, rdb)
	auth.Register(api, pool, cfg.JWTSecret)
	actors.Register(api, pool, cfg.JWTSecret, cfg.EvalActors)
	orders.Register(api, pool, rdb)
	payments.Register(api, pool, rdb, store, cfg.WebhookSecret)
	locations.Register(api, store)
	dispatch.Register(api, dispatch.New(pool, rdb, store, cfg))
	tracking.Register(api, hub)
	support.Register(api, pool, store, support.Config{
		Key: cfg.GeminiKey, SpareKey: cfg.GeminiKeySpare, Model: cfg.GeminiModel,
		HiveKey: cfg.HiveKey, HiveModel: cfg.HiveModel,
	})

	server := &http.Server{
		Addr:              cfg.Addr,
		Handler:           metrics.Middleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: it would cut off customers who are tracking an order.
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		server.Shutdown(grace) // stop taking new requests and finish the running ones
	}()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-finished // the database must stay open until the last request is done
	return nil
}

func serveMetrics(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, openStreams func() int) {
	if err := metrics.Serve(ctx, cfg.MetricsAddr, pool, openStreams); err != nil && ctx.Err() == nil {
		slog.Error("metrics stopped", "error", err)
	}
}
