package support

import (
	"testing"
	"time"
)

func TestTrusted(t *testing.T) {
	const results = `{"expected_arrival":"7:45 PM","minutes_until_arrival":12}`
	tests := []struct {
		stage, answer string
		want          bool
	}{
		{pickedUp, "Your order is on its way and should be delivered by 7:45 PM.", true},
		{beingCooked, "The restaurant is still preparing your order. It should arrive in 12 minutes.", true},
		{riderAssigned, "Your food is ready and the rider is on their way to the restaurant.", true},
		{riderAssigned, "Your food is waiting to be picked up.", true},
		{findingRider, "Your order is ready at the restaurant. We're finding a rider for it.", true},
		{delivered, "Your order was delivered.", true},
		{cancelled, "Your order was cancelled.", true},

		{pickedUp, "Your order was delivered.", false},
		{pickedUp, "It is *DELIVERED*.", false},
		{pickedUp, "Your order is ready for pickup.", false},
		{pickedUp, "It is still being prepared.", false},
		{delivered, "Your order is on the way.", false},
		{delivered, "It will be delivered soon.", false},
		{cancelled, "Your order is on its way.", false},
		{beingCooked, "Your order is ready.", false},
		{beingCooked, "The status is PICKED_UP.", false},
		{beingCooked, "The rider picked your order up.", false},
		{findingRider, "A rider has been assigned.", false},
		{riderAssigned, "The rider is on the way to you.", false},
		{paid, "The restaurant has accepted your order.", false},
		{unpaid, "Your payment was received.", false},
		{pickedUp, "It has not been delivered yet.", false}, // a deliberate false alarm
		{pickedUp, "It should arrive in 5 minutes.", false}, // our tools never said 5
		{pickedUp, "You will get a full refund.", false},
		{pickedUp, "आपका ऑर्डर पहुँच गया है।", false},
		{pickedUp, "  ", false},
	}
	for _, test := range tests {
		if got := trusted(test.answer, test.stage, results); got != test.want {
			t.Errorf("%s: %q: got %v, want %v", test.stage, test.answer, got, test.want)
		}
	}
}

// A model that repeats our own words must never be refused.
func TestOwnWordsAreTrusted(t *testing.T) {
	start := time.Now()
	reasons := map[string]string{ // the stage in which each reason first appears
		"restaurant_accept_slow": paid, "cooking_slow": beingCooked, "no_rider_available": findingRider,
		"riders_not_accepting": findingRider, "pickup_slow": riderAssigned, "delivery_slow": pickedUp,
	}
	for stage, text := range stageText {
		if !trusted("The order "+text, stage, "") {
			t.Errorf("%s: %q is refused", stage, text)
		}
		for _, f := range []facts{{Stage: stage}, {Stage: stage, Asker: "customer"}} {
			if plainAnswer(f) == "" {
				t.Errorf("%s has no plain answer", stage)
			}
		}
	}
	at := func(minute int) time.Time { return start.Add(time.Duration(minute) * time.Minute) }
	timelines := []timeline{
		{Events: []moment{{"PAID", start}}},
		{Events: []moment{{"ACCEPTED", start}}},
		{Events: []moment{{"READY", start}}},
		{Events: []moment{{"READY", start}, {"NO_RIDER_NEARBY", at(1)}}},
		{Events: []moment{{"READY", start}, {"OFFER_EXPIRED", at(1)}}},
		{Events: []moment{{"RIDER_ASSIGNED", start}}},
		{Events: []moment{{"PICKED_UP", start}}},
	}
	stages := []string{paid, beingCooked, findingRider, riderAssigned, pickedUp, delivered}
	for _, tl := range timelines {
		r := findReason(tl, at(60))
		reached := false
		for _, stage := range stages {
			reached = reached || stage == reasons[r.Code]
			if reached && !trusted(r.Text, stage, r.Text) {
				t.Errorf("%s: %q is refused", stage, r.Text)
			}
		}
		if !reached {
			t.Errorf("unexpected reason %+v", r)
		}
	}
}
