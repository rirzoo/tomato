package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"
)

// The rules that must always hold. One broken rule fails the run.
const (
	ruleDouble    = "Orders given to two riders"
	ruleTaken     = "Orders a rider won but could not deliver"
	ruleCapacity  = "Riders over capacity"
	ruleLost      = "Orders lost"
	ruleDuplicate = "Duplicate orders"
	ruleLate      = "Late accepts that worked"
	ruleForged    = "Forged or old webhooks that worked"
	ruleSlots     = "Riders whose slot count is wrong (database)"
)

var rules = []string{ruleDouble, ruleTaken, ruleCapacity, ruleLost, ruleDuplicate, ruleLate, ruleForged, ruleSlots}

type order struct {
	id       string
	customer actor
	pickup   point
	dropoff  point

	// Below: protected by the ledger's lock.
	readyAt   time.Time
	offered   bool
	rider     string
	delivered bool
	finished  bool // nothing more will happen to it
}

type sentPing struct {
	at   point
	sent time.Time
}

// ledger is the simulator's own record of what the server said. Everyone
// writes to it, so every method takes the lock.
type ledger struct {
	mu       sync.Mutex
	wanted   int // orders we set out to place
	open     int // orders not finished yet
	allDone  chan struct{}
	orders   map[string]*order
	broken   map[string][]string // rule -> what happened
	counts   map[string]int
	failures map[string]int             // "action: problem" -> times
	times    map[string][]time.Duration // action -> how long each took
	pings    map[string][]sentPing      // rider -> latest pings
	final    map[string]int             // status -> orders, at the end

	dbChecked bool
	dbErr     error
	dbTimes   string
}

func newLedger(orders int) *ledger {
	return &ledger{
		wanted: orders, open: orders, allDone: make(chan struct{}),
		orders: map[string]*order{}, broken: map[string][]string{}, counts: map[string]int{}, failures: map[string]int{},
		times: map[string][]time.Duration{}, pings: map[string][]sentPing{}, final: map[string]int{},
	}
}

func (l *ledger) broke(rule, format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.broken[rule] = append(l.broken[rule], fmt.Sprintf(format, args...))
}

func (l *ledger) count(what string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.counts[what] += n
}

func (l *ledger) took(action string, d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.times[action] = append(l.times[action], d)
}

func (l *ledger) failed(action, problem string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failures[action+": "+problem]++
	if problem == "no reply" {
		l.counts["no reply"]++
	}
}

// unexpected notes a refusal that should not happen. Status 0, 429 and 5xx
// were already noted when they arrived.
func (l *ledger) unexpected(ctx context.Context, action string, status int, reply []byte) {
	if ctx.Err() != nil || unclear(status) {
		return
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	json.Unmarshal(reply, &body) // no code is fine: the status still shows
	l.failed(action, fmt.Sprintf("status %d %s", status, body.Error.Code))
}

func (l *ledger) placed(id string, customer actor, dropoff point) *order {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.orders[id] != nil {
		// Two different requests, one order: the second meal never gets made.
		l.broken[ruleLost] = append(l.broken[ruleLost], "two different requests got the same order "+id)
	}
	o := &order{id: id, customer: customer, dropoff: dropoff}
	l.orders[id] = o
	return o
}

func (l *ledger) ready(o *order) {
	l.mu.Lock()
	defer l.mu.Unlock()
	o.readyAt = time.Now()
}

// offered notes that a rider sees an offer. It returns nil for an unknown order.
func (l *ledger) offered(orderID string) *order {
	l.mu.Lock()
	defer l.mu.Unlock()
	o := l.orders[orderID]
	if o != nil && !o.offered {
		o.offered = true
		l.times["READY to offer"] = append(l.times["READY to offer"], time.Since(o.readyAt))
	}
	return o
}

func (l *ledger) won(o *order, riderID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if o.rider != "" && o.rider != riderID {
		l.broken[ruleDouble] = append(l.broken[ruleDouble], fmt.Sprintf("order %s: riders %s and %s both won it", o.id, o.rider, riderID))
	}
	o.rider = riderID
}

func (l *ledger) delivered(o *order) {
	l.mu.Lock()
	o.delivered = true
	l.mu.Unlock()
	l.finish(o)
}

// finish closes an order: delivered or given up. o is nil if it was never placed.
func (l *ledger) finish(o *order) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if o != nil {
		if o.finished {
			return
		}
		o.finished = true
	}
	l.open--
	if l.open == 0 {
		close(l.allDone)
	}
}

func (l *ledger) progress() (placed, delivered int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, o := range l.orders {
		if o.delivered {
			delivered++
		}
	}
	return len(l.orders), delivered
}

func (l *ledger) pinged(riderID string, at point) {
	l.mu.Lock()
	defer l.mu.Unlock()
	recent := append(l.pings[riderID], sentPing{at, time.Now()})
	l.pings[riderID] = recent[max(0, len(recent)-10):]
}

// pingSentAt finds the ping behind a position shown to a customer. Redis GEO
// rounds positions by up to a metre, hence the small difference allowed.
func (l *ledger) pingSentAt(riderID string, at point) (time.Time, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	best, sent := 0.00001, time.Time{}
	for _, p := range l.pings[riderID] {
		if d := math.Hypot(p.at.Lat-at.Lat, p.at.Lng-at.Lng); d < best {
			best, sent = d, p.sent
		}
	}
	return sent, !sent.IsZero()
}

// checkFinalStates asks the server about every order we placed.
func (c *city) checkFinalStates(ctx context.Context) {
	l := c.ledger
	var wg sync.WaitGroup
	slots := make(chan struct{}, 10) // at most 10 requests at a time
	for _, o := range l.orders {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			status, reply, _ := c.http.send(ctx, request{action: "read order", method: "GET", path: "/api/orders/" + o.id, token: o.customer.Token})
			var body struct {
				Status string `json:"status"`
			}
			json.Unmarshal(reply, &body)
			switch {
			case status == http.StatusNotFound:
				body.Status = "MISSING"
				l.broke(ruleLost, "order %s no longer exists", o.id)
			case !ok(status) || body.Status == "":
				body.Status = "UNKNOWN"
				l.unexpected(ctx, "read order", status, reply)
			case body.Status == "CANCELLED":
				l.broke(ruleLost, "order %s was cancelled, and nobody asked for that", o.id)
			case o.delivered && body.Status != "DELIVERED":
				l.broke(ruleLost, "order %s was delivered but the server says %s", o.id, body.Status)
			}
			l.mu.Lock()
			l.final[body.Status]++
			l.mu.Unlock()
		})
	}
	wg.Wait()
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	return sorted[max(0, int(math.Ceil(p*float64(len(sorted))))-1)]
}

func sorted(times []time.Duration) []time.Duration {
	s := slices.Clone(times)
	slices.Sort(s)
	return s
}
