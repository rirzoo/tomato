package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// idleLimit ends a stream that has gone completely quiet, even without heartbeats.
const idleLimit = 90 * time.Second

type trackUpdate struct {
	Status string `json:"status"`
	Rider  *struct {
		ID string `json:"id"`
		point
	} `json:"rider"`
}

// follow watches an order until it is over, and reconnects if the stream breaks.
func (c *city) follow(ctx context.Context, o *order) {
	c.ledger.count("streams", 1)
	var lostAt time.Time // when the last stream broke; zero while connected
	for {
		done, gotUpdate := c.watch(ctx, o, lostAt)
		if done {
			c.ledger.count("streams that saw DELIVERED", 1)
			return
		}
		if ctx.Err() != nil {
			return
		}
		if gotUpdate || lostAt.IsZero() {
			lostAt = time.Now()
			c.ledger.count("streams broken", 1)
		}
		if !wait(ctx, 500*time.Millisecond) {
			return
		}
	}
}

// watch reads one stream until it ends. done means the order was delivered.
func (c *city) watch(ctx context.Context, o *order, lostAt time.Time) (done, gotUpdate bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(idleLimit, cancel)
	defer idle.Stop()
	res, err := c.http.do(ctx, request{method: "GET", path: "/api/orders/" + o.id + "/track", token: o.customer.Token,
		headers: map[string]string{"Accept": "text/event-stream"}})
	if err != nil {
		if ctx.Err() == nil {
			c.ledger.failed("track", "no reply")
		}
		return false, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		reply, _ := io.ReadAll(io.LimitReader(res.Body, 1000))
		c.ledger.unexpected(ctx, "track", res.StatusCode, reply)
		return false, false
	}

	var last trackUpdate
	lines := bufio.NewScanner(res.Body)
	for lines.Scan() {
		idle.Reset(idleLimit)
		data, found := strings.CutPrefix(lines.Text(), "data:")
		if !found {
			continue
		}
		var u trackUpdate
		if err := json.Unmarshal([]byte(data), &u); err != nil {
			c.ledger.failed("track", "unreadable update")
			continue
		}
		c.ledger.count("updates", 1)
		if !gotUpdate && !lostAt.IsZero() {
			c.ledger.took("tracking gap", time.Since(lostAt))
		}
		gotUpdate = true
		// The first position we get of a rider can be up to 5 seconds old
		// already, so only a change of position counts.
		if u.Rider != nil && last.Rider != nil && u.Rider.ID == last.Rider.ID && u.Rider.point != last.Rider.point {
			if sent, found := c.ledger.pingSentAt(u.Rider.ID, u.Rider.point); found {
				c.ledger.took("ping to customer", time.Since(sent))
			}
		}
		last = u
		if u.Status == "DELIVERED" || u.Status == "CANCELLED" {
			return true, true
		}
	}
	return false, gotUpdate
}
