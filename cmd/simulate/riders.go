package main

import (
	"context"
	"encoding/json"
	"math"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

type point struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

const degreesPerKm = 1 / 111.2

// near returns a random point at most km away.
func (p point) near(rng *rand.Rand, km float64) point {
	distance, angle := km*degreesPerKm*math.Sqrt(rng.Float64()), rng.Float64()*2*math.Pi
	return point{p.Lat + distance*math.Cos(angle), p.Lng + distance*math.Sin(angle)/math.Cos(p.Lat*math.Pi/180)}
}

// km is the straight-line distance; the city is small enough to treat as flat.
func (p point) km(q point) float64 {
	return math.Hypot(q.Lat-p.Lat, (q.Lng-p.Lng)*math.Cos(p.Lat*math.Pi/180)) / degreesPerKm
}

// towards returns the point a share of the way (0 to 1) from p to q.
func (p point) towards(q point, share float64) point {
	return point{p.Lat + (q.Lat-p.Lat)*share, p.Lng + (q.Lng-p.Lng)*share}
}

type rider struct {
	actor
	city *city
	rng  *rand.Rand // used only by workLoop

	mu sync.Mutex // both loops use the position
	at point

	// Below: used only by workLoop.
	jobs     []*order // orders this rider holds; the first is being delivered
	pickedUp bool     // whether that is true of the first job
	legFrom  point
	legStart time.Time
	handled  map[string]bool      // offers already accepted or ignored
	ignored  map[string]time.Time // ignored offers, to be accepted too late
}

func (c *city) newRider(i int) *rider {
	rng := newRand(c.cfg.seed, uint64(i)+1)
	return &rider{actor: c.actors.Riders[i], city: c, rng: rng, at: c.centre.near(rng, 2),
		handled: map[string]bool{}, ignored: map[string]time.Time{}}
}

func (r *rider) position() point {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.at
}

// pingLoop has its own goroutine so that a slow accept can't delay a ping.
func (r *rider) pingLoop(ctx context.Context, i int) {
	rng := newRand(r.city.cfg.seed, uint64(i)+1_000_000)
	every := r.city.cfg.pingEvery
	if !wait(ctx, every*time.Duration(i)/time.Duration(r.city.cfg.riders)) { // spread them out
		return
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		// GPS is never exact. The small error also makes every ping different,
		// so a customer's update can be matched to the ping it came from.
		at := r.position().near(rng, 0.02)
		r.city.ledger.pinged(r.ID, at)
		req := request{action: "ping", method: "POST", path: "/api/riders/" + r.ID + "/location", token: r.Token, body: toJSON(at)}
		if status, reply := r.city.http.once(ctx, req); !ok(status) {
			r.city.ledger.unexpected(ctx, "ping", status, reply)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// workLoop does one thing at a time: look at offers, then drive a little.
func (r *rider) workLoop(ctx context.Context) {
	if !wait(ctx, time.Duration(r.rng.Float64()*float64(r.city.cfg.pollEvery))) {
		return
	}
	tick := time.NewTicker(r.city.cfg.pollEvery)
	defer tick.Stop()
	for {
		r.checkOffers(ctx)
		r.drive(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (r *rider) checkOffers(ctx context.Context) {
	l := r.city.ledger
	status, reply := r.city.http.once(ctx, request{action: "list offers", method: "GET", path: "/api/riders/" + r.ID + "/offers", token: r.Token})
	var list struct {
		Offers []struct {
			OfferID string `json:"offer_id"`
			OrderID string `json:"order_id"`
		} `json:"offers"`
	}
	if err := json.Unmarshal(reply, &list); !ok(status) || err != nil {
		l.unexpected(ctx, "list offers", status, reply)
		return
	}

	// A slot is taken by every order held and every open offer.
	slots := len(r.jobs)
	open := map[string]bool{}
	for _, offer := range list.Offers {
		open[offer.OfferID] = true
		if !r.holds(offer.OrderID) {
			slots++
		}
	}
	if slots > r.Capacity {
		l.broke(ruleCapacity, "rider %s has %d orders and offers, capacity %d", r.ID, slots, r.Capacity)
	}

	for _, offer := range list.Offers {
		if r.handled[offer.OfferID] {
			continue
		}
		r.handled[offer.OfferID] = true
		o := l.offered(offer.OrderID)
		if o == nil {
			l.count("offers for orders of another run", 1)
			continue
		}
		if r.rng.Float64() < r.city.cfg.ignore {
			l.count("offers ignored", 1)
			r.ignored[offer.OfferID] = time.Now()
			continue
		}
		r.accept(ctx, offer.OfferID, o)
	}

	// Come back to ignored offers once their time is up.
	for id, since := range r.ignored {
		if open[id] && time.Since(since) < r.city.cfg.offerTTL+time.Second {
			continue
		}
		delete(r.ignored, id)
		l.count("late accepts tried", 1)
		if status, reply := r.sendAccept(ctx, "late accept", id); ok(status) {
			l.broke(ruleLate, "rider %s accepted offer %s after its time was up", r.ID, id)
		} else if status != http.StatusConflict {
			l.unexpected(ctx, "late accept", status, reply)
		}
	}
}

func (r *rider) holds(orderID string) bool {
	for _, o := range r.jobs {
		if o.id == orderID {
			return true
		}
	}
	return false
}

func (r *rider) sendAccept(ctx context.Context, action, offerID string) (int, []byte) {
	status, reply, _ := r.city.http.send(ctx, request{action: action, method: "POST",
		path: "/api/riders/" + r.ID + "/offers/" + offerID + "/accept", token: r.Token})
	return status, reply
}

func (r *rider) accept(ctx context.Context, offerID string, o *order) {
	l := r.city.ledger
	replies := make([]int, 1)
	if r.rng.Float64() < 0.2 {
		replies = make([]int, 2) // a double tap: must still count once
		l.count("accepts sent twice", 1)
	}
	var wg sync.WaitGroup
	for i := range replies {
		wg.Go(func() {
			var reply []byte
			replies[i], reply = r.sendAccept(ctx, "accept", offerID)
			if !ok(replies[i]) && replies[i] != http.StatusConflict {
				l.unexpected(ctx, "accept", replies[i], reply)
			}
		})
	}
	wg.Wait()
	if !ok(replies[0]) && !ok(replies[len(replies)-1]) {
		l.count("accepts refused", 1)
		return
	}
	l.won(o, r.ID)
	r.jobs = append(r.jobs, o)
	if len(r.jobs) > r.Capacity {
		l.broke(ruleCapacity, "rider %s holds %d orders, capacity %d", r.ID, len(r.jobs), r.Capacity)
	}
}

// drive moves the rider along: to the restaurant, then to the customer.
//
// The API doesn't tell riders where a restaurant is. The test restaurants are
// created around the centre, so that is where riders pick up, unless -kmh is
// set: then the positions come from the database.
func (r *rider) drive(ctx context.Context) {
	if len(r.jobs) == 0 {
		return
	}
	job, target := r.jobs[0], r.jobs[0].pickup
	if r.pickedUp {
		target = job.dropoff
	}
	if r.legStart.IsZero() {
		r.legStart, r.legFrom = time.Now(), r.position()
	}
	leg := r.city.cfg.trip / 2
	if kmh := r.city.cfg.kmh; kmh > 0 {
		leg = max(time.Millisecond, time.Duration(r.legFrom.km(target)/kmh*float64(time.Hour)))
	}
	share := min(1, float64(time.Since(r.legStart))/float64(leg))
	r.mu.Lock()
	r.at = r.legFrom.towards(target, share)
	r.mu.Unlock()
	if share < 1 {
		return
	}

	next := "PICKED_UP"
	if r.pickedUp {
		next = "DELIVERED"
	}
	r.legStart = time.Time{}
	status := r.city.http.move(ctx, job, r.Token, next)
	switch {
	case unclear(status):
		return // still holding the order, so try again soon
	case !ok(status):
		r.city.ledger.broke(ruleTaken, "order %s: rider %s could not set %s, status %d", job.id, r.ID, next, status)
		r.city.ledger.finish(job)
	case next == "PICKED_UP":
		r.pickedUp = true
		return
	default:
		r.city.ledger.delivered(job)
	}
	r.jobs, r.pickedUp = r.jobs[1:], false
}
