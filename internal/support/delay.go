package support

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/events"
)

// The steps an order goes through after payment. Each one can cause a delay.
const (
	accepting    = "accepting"
	cooking      = "cooking"
	waiting      = "waiting"
	toRestaurant = "to restaurant"
	toCustomer   = "to customer"
)

// stepAfter says which step starts when an event happens. Events that aren't
// here, such as OFFERED, don't move the order.
var stepAfter = map[string]string{
	events.Paid:          accepting,
	events.Accepted:      cooking,
	events.Ready:         waiting,
	events.RiderAssigned: toRestaurant,
	events.RiderReleased: waiting,
	events.PickedUp:      toCustomer,
	events.Delivered:     "",
	events.Cancelled:     "",
}

// How long each step should take. Cooking uses the restaurant's own prep time.
const (
	expectedAccept = 2 * time.Minute
	expectedWait   = time.Minute
	expectedPickup = 10 * time.Minute
	rideMinPerKm   = 4 // straight-line km; roads being longer is included
)

type Reason struct {
	Code string `json:"code" enum:"restaurant_accept_slow,cooking_slow,no_rider_available,riders_not_accepting,pickup_slow,delivery_slow,none"`
	Text string `json:"text" doc:"The reason in one plain sentence"`

	overrun int // minutes longer than expected
}

type moment struct {
	Type string
	At   time.Time
}

type timeline struct {
	PrepMinutes int
	RideKm      float64  // restaurant to customer, in a straight line
	Events      []moment // oldest first
}

// findReason compares each finished or running step with its expected time and
// returns the one that overran most. The AI has no part in this.
func findReason(t timeline, now time.Time) Reason {
	step, since := "", time.Time{}
	spent := map[string]time.Duration{}

	// Offers happen while the order waits, so they are measured separately.
	var offeredAt time.Time
	var ignored time.Duration // time lost on offers nobody accepted
	expired, noRiderNearby := false, false

	for _, e := range t.Events {
		switch e.Type {
		case events.Offered:
			offeredAt = e.At
		case events.OfferExpired:
			expired = true
			if !offeredAt.IsZero() {
				ignored += e.At.Sub(offeredAt)
				offeredAt = time.Time{}
			}
		case events.NoRiderNearby:
			noRiderNearby = true
		}
		next, moves := stepAfter[e.Type]
		if !moves {
			continue
		}
		spent[step] += e.At.Sub(since)
		if e.Type == events.RiderReleased {
			// The order went back in line. Only the latest rider's trip counts,
			// and the time the released rider held it was not waiting time.
			spent[toRestaurant] = 0
		}
		step, since = next, e.At
	}
	spent[step] += now.Sub(since) // the step still running

	// Either nobody was free, or riders were free but let their offers run out.
	waitCode, waitText := "no_rider_available", "The order waited in line for a free rider, which took about %s longer than expected."
	switch {
	case expired && (!noRiderNearby || ignored*2 >= spent[waiting]):
		waitCode, waitText = "riders_not_accepting", "The riders we asked didn't take the order in time, which added about %s."
	case noRiderNearby:
		waitText = "No free rider was close enough to the restaurant, which added about %s."
	}

	worst := Reason{Code: "none", Text: "No single step has taken much longer than expected."}
	for _, s := range []struct {
		step     string
		expected time.Duration
		code     string
		text     string
	}{
		{accepting, expectedAccept, "restaurant_accept_slow", "The restaurant took about %s longer than expected to accept the order."},
		{cooking, time.Duration(t.PrepMinutes) * time.Minute, "cooking_slow", "The kitchen needed about %s longer than planned to cook the food."},
		{waiting, expectedWait, waitCode, waitText},
		{toRestaurant, expectedPickup, "pickup_slow", "The rider needed about %s longer than expected to reach the restaurant and collect the food."},
		{toCustomer, time.Duration(t.RideKm * rideMinPerKm * float64(time.Minute)), "delivery_slow", "The ride to the customer took about %s longer than expected."},
	} {
		// Whole minutes only: a few seconds over is not a reason.
		if over := int((spent[s.step] - s.expected).Minutes()); over > worst.overrun {
			worst = Reason{Code: s.code, Text: fmt.Sprintf(s.text, minutes(over)), overrun: over}
		}
	}
	return worst
}

func minutes(n int) string {
	if n == 1 {
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", n)
}

// minutesUntil rounds up, so one second still counts as a minute.
func minutesUntil(from, to time.Time) int { return int(math.Ceil(to.Sub(from).Minutes())) }

// readReasons finds the delay reason of several orders with two queries.
func readReasons(ctx context.Context, q db.Querier, orderIDs []string) (map[string]Reason, error) {
	timelines := map[string]timeline{}
	rows, err := q.Query(ctx, `
		SELECT o.id::text, r.prep_minutes, r.lat, r.lng, o.dropoff_lat, o.dropoff_lng
		FROM orders o JOIN restaurants r ON r.id = o.restaurant_id
		WHERE o.id = ANY($1::uuid[])`, orderIDs)
	if err != nil {
		return nil, err
	}
	var id string
	var t timeline
	var from, to eta.Point
	_, err = pgx.ForEachRow(rows, []any{&id, &t.PrepMinutes, &from.Lat, &from.Lng, &to.Lat, &to.Lng}, func() error {
		t.RideKm = eta.DistanceKm(from, to)
		timelines[id] = t
		return nil
	})
	if err != nil {
		return nil, err
	}

	rows, err = q.Query(ctx, `
		SELECT order_id::text, type, created_at FROM order_events
		WHERE order_id = ANY($1::uuid[]) ORDER BY id`, orderIDs)
	if err != nil {
		return nil, err
	}
	var e moment
	_, err = pgx.ForEachRow(rows, []any{&id, &e.Type, &e.At}, func() error {
		t := timelines[id]
		t.Events = append(t.Events, e)
		timelines[id] = t
		return nil
	})
	if err != nil {
		return nil, err
	}

	now := time.Now()
	reasons := make(map[string]Reason, len(timelines))
	for id, t := range timelines {
		reasons[id] = findReason(t, now)
	}
	return reasons, nil
}
