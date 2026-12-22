package web

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const intro = `Order dispatch and live tracking.

**Try an order:** log in with ` + "`POST /api/auth/login`" + ` (demo logins are in the README) and press Authorize.
Pick a restaurant's item IDs from ` + "`GET /api/restaurants/{id}/menu`" + `, then send them to ` + "`POST /api/orders`" + `.
The restaurant sees the order once the payment webhook arrives.`

// New returns the router and the Huma API that the other packages add endpoints to.
func New() (*http.ServeMux, huma.API) {
	mux := http.NewServeMux()
	cfg := huma.DefaultConfig("Tomato Live", "1.0.0")
	cfg.Info.Description = intro
	cfg.CreateHooks = nil                         // don't add "$schema" to responses: the contract is exact
	cfg.AllowAdditionalPropertiesByDefault = true // ignore unknown fields instead of refusing them
	cfg.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		"token": {Type: "http", Scheme: "bearer", BearerFormat: "JWT"},
	}
	api := humago.New(mux, cfg)
	// Someone who opens the bare link sees the docs.
	mux.Handle("GET /{$}", http.RedirectHandler("/docs", http.StatusFound))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		WriteError(w, http.StatusNotFound, "not_found", "There is no such endpoint. See /docs.")
	})
	return mux, api
}

type healthOutput struct {
	Status int
	Body   struct {
		Status   string `json:"status" enum:"ok,degraded,down"`
		Postgres string `json:"postgres" enum:"up,down"`
		Redis    string `json:"redis" enum:"up,down"`
	}
}

// RegisterHealth adds GET /health. Without Postgres nothing works (503).
// Without Redis we keep going on the backup, so that is only "degraded".
func RegisterHealth(api huma.API, pool *pgxpool.Pool, rdb *redis.Client) {
	huma.Register(api, huma.Operation{
		OperationID: "health", Method: http.MethodGet, Path: "/health",
		Summary: "Is the service working?", Tags: []string{"System"},
	}, func(ctx context.Context, _ *struct{}) (*healthOutput, error) {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		out := &healthOutput{Status: http.StatusOK}
		out.Body.Status, out.Body.Postgres, out.Body.Redis = "ok", "up", "up"
		if rdb.Ping(ctx).Err() != nil {
			out.Body.Status, out.Body.Redis = "degraded", "down"
		}
		if pool.Ping(ctx) != nil {
			out.Status, out.Body.Status, out.Body.Postgres = http.StatusServiceUnavailable, "down", "down"
		}
		return out, nil
	})
}

// ClientIP is the caller's address. Caddy, our only entry point, sets
// X-Forwarded-For itself and drops whatever the client put there.
func ClientIP(ctx huma.Context) string {
	if ip := ctx.Header("X-Forwarded-For"); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(ctx.RemoteAddr())
	if err != nil {
		return ctx.RemoteAddr()
	}
	return host
}
