package main

import (
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"time"
)

type menuItem struct {
	ID string `json:"id"`
}

// plan is everything random about one order, chosen before the run starts.
type plan struct {
	at                    time.Duration // when to place it
	customer              actor
	restaurant            actor
	dropoff               point
	body                  []byte
	tracked               bool
	twice, forged, repaid bool // the awkward cases to try on this order
	stale                 bool // the forged webhook is a correctly signed but old one
}

func (c *city) plan(rng *rand.Rand, i int) plan {
	customer := i % len(c.actors.Customers)
	restaurant := rng.IntN(len(c.actors.Restaurants))
	type line struct {
		ItemID   string `json:"item_id"`
		Quantity int    `json:"quantity"`
	}
	var lines []line
	menu := c.menus[restaurant]
	for _, k := range rng.Perm(len(menu))[:min(len(menu), 1+rng.IntN(3))] {
		lines = append(lines, line{menu[k].ID, 1 + rng.IntN(2)})
	}
	p := plan{
		at:         c.cfg.over * time.Duration(i) / time.Duration(c.cfg.orders),
		customer:   c.actors.Customers[customer],
		restaurant: c.actors.Restaurants[restaurant],
		dropoff:    c.centre.near(rng, 2),
		tracked:    customer < c.cfg.track,
		twice:      rng.Float64() < 0.1,
		forged:     rng.Float64() < 0.1,
		repaid:     rng.Float64() < 0.1,
		stale:      rng.IntN(2) == 0,
	}
	p.body = toJSON(map[string]any{"restaurant_id": p.restaurant.ID, "items": lines, "dropoff": p.dropoff})
	return p
}

// playOrder is the customer, the payment provider and the restaurant of one
// order. Once the food is ready, the riders take over.
func (c *city) playOrder(ctx context.Context, p plan, trackers *sync.WaitGroup) {
	if !wait(ctx, p.at) {
		return
	}
	o, amount := c.place(ctx, p)
	if o == nil {
		c.ledger.finish(nil)
		return
	}
	if p.tracked {
		trackers.Go(func() { c.follow(ctx, o) })
	}
	if !c.pay(ctx, p, o, amount) || !ok(c.http.move(ctx, o, p.restaurant.Token, "ACCEPTED")) || !wait(ctx, c.cfg.cook) {
		c.ledger.finish(o)
		return
	}
	c.ledger.ready(o) // before sending: an offer can appear before our reply does
	if !ok(c.http.move(ctx, o, p.restaurant.Token, "READY")) {
		c.ledger.finish(o)
	}
}

func (c *city) place(ctx context.Context, p plan) (*order, json.Number) {
	r := request{action: "place order", method: "POST", path: "/api/orders", token: p.customer.Token, body: p.body,
		headers: map[string]string{"Idempotency-Key": crand.Text()}}
	type result struct {
		ID    string      `json:"id"`
		Total json.Number `json:"total"` // kept as text, so paying it back can't round it
	}
	copies := make([]result, 1)
	if p.twice {
		copies = make([]result, 2) // an impatient customer taps the button twice
		c.ledger.count("orders sent twice", 1)
	}
	var wg sync.WaitGroup
	for i := range copies {
		wg.Go(func() {
			status, reply, _ := c.http.send(ctx, r)
			if err := json.Unmarshal(reply, &copies[i]); !ok(status) || err != nil || copies[i].ID == "" {
				copies[i] = result{}
				c.ledger.unexpected(ctx, r.action, status, reply)
			}
		})
	}
	wg.Wait()
	first := copies[0]
	if p.twice {
		second := copies[1]
		if first.ID == "" {
			first = second
		} else if second.ID != "" && second.ID != first.ID {
			c.ledger.broke(ruleDuplicate, "one request made two orders: %s and %s", first.ID, second.ID)
		}
	}
	if first.ID == "" {
		return nil, ""
	}
	o := c.ledger.placed(first.ID, p.customer, p.dropoff)
	o.pickup = c.centre
	if at, known := c.shops[p.restaurant.ID]; known {
		o.pickup = at
	}
	return o, first.Total
}

// pay plays the payment provider, and sometimes a thief who tries first.
func (c *city) pay(ctx context.Context, p plan, o *order, amount json.Number) bool {
	body := toJSON(map[string]any{"id": "evt_" + crand.Text(), "type": "payment.succeeded",
		"data": map[string]any{"order_id": o.id, "amount": amount}})
	webhook := func(action, secret string, at time.Time) (int, []byte) {
		status, reply, _ := c.http.send(ctx, request{action: action, method: "POST", path: "/api/payments/webhook",
			body: body, headers: map[string]string{"X-Signature": sign(secret, at, body)}})
		return status, reply
	}

	if p.forged {
		c.ledger.count("forged webhooks", 1)
		secret, at := "not-the-secret", time.Now()
		if p.stale {
			secret, at = c.cfg.secret, time.Now().Add(-time.Hour)
		}
		if status, _ := webhook("forged webhook", secret, at); ok(status) {
			c.ledger.broke(ruleForged, "order %s: a forged or old webhook got status %d", o.id, status)
		}
		// An unpaid order must stay out of the restaurant's reach.
		status, _, _ := c.http.send(ctx, request{action: "accept unpaid order", method: "POST",
			path: "/api/orders/" + o.id + "/status", token: p.restaurant.Token, body: []byte(`{"status":"ACCEPTED"}`)})
		if ok(status) {
			c.ledger.broke(ruleForged, "order %s could be accepted without a real payment", o.id)
		}
	}

	times := 1
	if p.repaid {
		times = 2 // providers repeat a webhook when they are unsure it arrived
		c.ledger.count("repeated webhooks", 1)
	}
	for range times {
		if status, reply := webhook("webhook", c.cfg.secret, time.Now()); !ok(status) {
			c.ledger.unexpected(ctx, "webhook", status, reply)
			return false
		}
	}
	return true
}

// sign makes the X-Signature header described in the brief.
func sign(secret string, at time.Time, body []byte) string {
	t := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(t + "."))
	mac.Write(body)
	return fmt.Sprintf("t=%s,v1=%s", t, hex.EncodeToString(mac.Sum(nil)))
}
