package tracking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/jackc/pgx/v5"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/progress"
	"github.com/rirzoo/tomato/internal/web"
)

// writeLimit ends a stream whose client has stopped reading.
const writeLimit = 10 * time.Second

type update struct {
	OrderID    string     `json:"order_id"`
	Status     string     `json:"status"`
	Rider      *rider     `json:"rider"` // null until a rider with a known position is assigned
	ETA        *time.Time `json:"eta"`   // null once delivered or cancelled
	ETAMinutes *int       `json:"eta_minutes"`
	PromisedAt *time.Time `json:"promised_at"`
	Late       bool       `json:"late"`
}

type rider struct {
	ID     string    `json:"id"`
	Lat    float64   `json:"lat"`
	Lng    float64   `json:"lng"`
	SeenAt time.Time `json:"seen_at"`
}

func newUpdate(p progress.Progress) update {
	u := update{OrderID: p.OrderID, Status: p.Status, ETA: p.ETA, PromisedAt: p.PromisedAt, Late: p.Late}
	if p.Rider != nil {
		u.Rider = &rider{ID: p.RiderID, Lat: p.Rider.Point.Lat, Lng: p.Rider.Point.Lng, SeenAt: p.Rider.SeenAt}
	}
	if p.ETA != nil {
		minutes := max(0, int(math.Ceil(time.Until(*p.ETA).Minutes())))
		u.ETAMinutes = &minutes
	}
	return u
}

type trackInput struct {
	ID string `path:"id" format:"uuid" minLength:"36" maxLength:"36" doc:"Order ID"`
}

const example = `event: update
data: {"order_id":"7b0e4a52-6a0b-4c1e-9a59-0d2f5a3f1c11","status":"PICKED_UP","rider":{"id":"c2a7c1de-93f4-4b38-8a43-5a3c8ab0f001","lat":12.9801,"lng":77.5946,"seen_at":"2026-12-22T10:15:04Z"},"eta":"2026-12-22T10:21:30Z","eta_minutes":7,"promised_at":"2026-12-22T10:30:00Z","late":false}

: ping

`

func Register(api huma.API, h *Hub) {
	huma.Register(api, auth.Only(huma.Operation{
		OperationID: "track-order", Method: http.MethodGet, Path: "/api/orders/{id}/track",
		Summary: "Watch my order live (SSE)", Tags: []string{"Orders"},
		Description: "Server-Sent Events: the reply stays open and the server keeps adding to it. " +
			"The current state arrives at once, then one `update` event for every change of status, rider position or ETA. " +
			"Lines starting with `:` only keep the connection alive. " +
			"The stream ends after `DELIVERED` or `CANCELLED`.\n\n" +
			"Try it with `curl -N -H \"Authorization: Bearer <token>\" <server>/api/orders/<id>/track`.",
		Errors: []int{http.StatusNotFound, http.StatusUnprocessableEntity},
		Responses: map[string]*huma.Response{"200": {
			Description: "A stream of `update` events",
			Content: map[string]*huma.MediaType{"text/event-stream": {
				Schema: &huma.Schema{Type: huma.TypeString}, Example: example,
			}},
		}},
	}, auth.Customer, auth.Admin), func(ctx context.Context, in *trackInput) (*huma.StreamResponse, error) {
		// Check permission now: once a stream has started, the status code is
		// already sent. The ID is read back because Redis messages use
		// Postgres's lowercase spelling of it.
		var orderID, customerID string
		err := h.pool.QueryRow(ctx, `SELECT id::text, customer_id::text FROM orders WHERE id = $1`, in.ID).
			Scan(&orderID, &customerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, web.Fail(http.StatusNotFound, "order_not_found", "There is no such order.")
		}
		if err != nil {
			return nil, err
		}
		if user := auth.From(ctx); user.Role != auth.Admin && user.ID != customerID {
			return nil, web.Fail(http.StatusForbidden, "forbidden", "This is not your order.")
		}
		return &huma.StreamResponse{Body: func(hctx huma.Context) {
			_, w := humago.Unwrap(hctx)
			h.stream(hctx.Context(), w, orderID)
		}}, nil
	})
}

// stream sends the order's state until it is final, the client leaves or the
// server shuts down.
func (h *Hub) stream(ctx context.Context, w http.ResponseWriter, orderID string) {
	h.open.Add(1)
	defer h.open.Add(-1)

	// A stream outlives the server's usual limits for one request.
	conn := http.NewResponseController(w)
	conn.SetReadDeadline(time.Time{})
	defer conn.SetWriteDeadline(time.Time{}) // the connection may be used again
	send := func(text string) error {
		conn.SetWriteDeadline(time.Now().Add(writeLimit))
		if _, err := fmt.Fprint(w, text); err != nil {
			return err
		}
		return conn.Flush() // don't let it wait in a buffer
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // tells proxies not to hold events back

	// Watch before the first read, so a change in between still wakes us.
	wake := make(nudge, 1)
	h.watch("order:"+orderID, wake)
	defer h.unwatch("order:"+orderID, wake)
	riderID := ""
	defer func() { h.unwatch("rider:"+riderID, wake) }()

	heartbeat := time.NewTicker(h.heartbeat)
	defer heartbeat.Stop()
	var last []byte
	for {
		p, err := progress.Read(ctx, h.pool, h.store, orderID)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// Keep the stream: the next read may work.
			slog.Error("tracking could not read the order", "order", orderID, "error", err)
		} else {
			if p.RiderID != riderID {
				h.unwatch("rider:"+riderID, wake)
				riderID = p.RiderID
				if riderID != "" {
					h.watch("rider:"+riderID, wake)
					wake.send() // the rider may have moved since the read above
				}
			}
			data, err := json.Marshal(newUpdate(p))
			if err != nil {
				slog.Error("tracking could not encode the order", "order", orderID, "error", err)
				return
			}
			if !bytes.Equal(data, last) {
				if send("event: update\ndata: "+string(data)+"\n\n") != nil {
					return
				}
				last = data
			}
			if p.Status == "DELIVERED" || p.Status == "CANCELLED" {
				return
			}
		}

		wait := h.refresh
		if !h.connected.Load() {
			wait = h.refreshDown
		}
		select {
		case <-wake:
		case <-time.After(wait):
		case <-heartbeat.C:
			if send(": ping\n\n") != nil {
				return
			}
		case <-ctx.Done():
			return
		case <-h.stopped:
			return
		}
	}
}
