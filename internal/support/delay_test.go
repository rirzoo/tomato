package support

import (
	"testing"
	"time"

	"github.com/rirzoo/tomato/internal/events"
)

func TestFindReason(t *testing.T) {
	start := time.Now()
	at := func(minute float64, eventType string) moment {
		return moment{eventType, start.Add(time.Duration(minute * float64(time.Minute)))}
	}
	paid, accepted, ready := at(0, events.Paid), at(1, events.Accepted), at(14, events.Ready)

	tests := []struct {
		name    string
		events  []moment
		now     float64 // minutes after payment
		code    string
		overrun int
	}{
		{"no events", nil, 60, "none", 0},
		{"everything in time", []moment{paid, accepted, ready, at(14.5, events.RiderAssigned), at(20, events.PickedUp), at(27, events.Delivered)}, 500, "none", 0},
		{"a few seconds over", []moment{paid}, 2.5, "none", 0},
		{"not accepted yet", []moment{paid}, 9, "restaurant_accept_slow", 7},
		{"accepted late", []moment{paid, at(8, events.Accepted)}, 10, "restaurant_accept_slow", 6},
		{"still cooking", []moment{paid, accepted}, 21, "cooking_slow", 5},
		{"nobody nearby", []moment{paid, accepted, ready, at(14.1, events.NoRiderNearby)}, 20, "no_rider_available", 5},
		{"just waiting", []moment{paid, accepted, ready}, 20, "no_rider_available", 5},
		{"offers ignored", []moment{
			paid, accepted, ready, at(14, events.Offered), at(16, events.OfferExpired), at(16, events.Offered), at(18, events.OfferExpired),
		}, 18, "riders_not_accepting", 3},
		{"one offer ignored, but mostly nobody nearby", []moment{
			paid, accepted, ready, at(14, events.Offered), at(14.5, events.OfferExpired), at(14.6, events.NoRiderNearby),
		}, 25, "no_rider_available", 10},
		{"slow to the restaurant", []moment{paid, accepted, ready, at(14.5, events.RiderAssigned)}, 30, "pickup_slow", 5},
		{"slow to the customer", []moment{paid, accepted, ready, at(14.5, events.RiderAssigned), at(20, events.PickedUp), at(37, events.Delivered)}, 500, "delivery_slow", 9},
		{"the worst step wins", []moment{paid, at(6, events.Accepted), at(41, events.Ready), at(44, events.RiderAssigned)}, 45, "cooking_slow", 20},
		{"alerts don't move the order", []moment{paid, accepted, ready, at(14.5, events.RiderAssigned), at(20, events.AlertSilent)}, 30, "pickup_slow", 5},
		// 14 to 14.5 and 40 to 40.5 is one minute of waiting. The first rider's
		// 25 minutes are neither waiting nor the second rider's fault.
		{"released, then in time", []moment{
			paid, accepted, ready, at(14.5, events.RiderAssigned), at(40, events.RiderReleased), at(40.5, events.RiderAssigned),
		}, 45, "none", 0},
		{"released, waiting again", []moment{
			paid, accepted, ready, at(14.5, events.RiderAssigned), at(40, events.RiderReleased), at(40, events.NoRiderNearby),
		}, 46, "no_rider_available", 5},
		{"released, second rider slow", []moment{
			paid, accepted, ready, at(14.5, events.RiderAssigned), at(20, events.RiderReleased), at(20.5, events.RiderAssigned),
		}, 34, "pickup_slow", 3},
		{"cancelled long ago", []moment{paid, at(1, events.Cancelled)}, 500, "none", 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// 2 km takes 8 minutes.
			got := findReason(timeline{PrepMinutes: 15, RideKm: 2, Events: test.events}, at(test.now, "").At)
			if got.Code != test.code || got.overrun != test.overrun || got.Text == "" {
				t.Errorf("got %+v, want %s, %d minutes", got, test.code, test.overrun)
			}
		})
	}
}
