package eta

import (
	"testing"
	"time"
)

var (
	restaurant = Point{Lat: 12.9716, Lng: 77.5946}
	now        = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
)

// north is a point some km north of the restaurant (1 degree is about 111.2 km).
func north(km float64) Point { return Point{Lat: restaurant.Lat + km/111.195, Lng: restaurant.Lng} }

func ptr[T any](v T) *T { return &v }

func TestDistance(t *testing.T) {
	bangalore, delhi := restaurant, Point{Lat: 28.6139, Lng: 77.2090}
	for _, c := range []struct {
		name     string
		a, b     Point
		min, max float64
	}{
		{"same place", bangalore, bangalore, 0, 0},
		{"Bangalore to Delhi", bangalore, delhi, 1735, 1745},
		{"other direction", delhi, bangalore, 1735, 1745},
		{"across the date line", Point{0, 179.9}, Point{0, -179.9}, 22, 23},
		{"opposite sides of the Earth", Point{0, 0}, Point{0, 180}, 20000, 20030},
	} {
		if d := DistanceKm(c.a, c.b); !(d >= c.min && d <= c.max) {
			t.Errorf("%s: %.2f km, want %v to %v", c.name, d, c.min, c.max)
		}
	}
}

func TestRemaining(t *testing.T) {
	// 5 km to the customer is 19.5 minutes: 5 * 1.3 / 20 hours.
	base := Facts{PrepMinutes: 15, Restaurant: restaurant, Dropoff: north(5), FreeSlots: 3, TotalSlots: 4}
	for _, c := range []struct {
		name    string
		change  func(*Facts)
		minutes float64
	}{
		{"unpaid: cook 15 + match 1 + pickup 5.85 + ride", func(f *Facts) { f.Status = "PLACED" }, 41.35},
		{"paid 10 min ago: 5 min of cooking left", func(f *Facts) { f.Status, f.PaidAt = "ACCEPTED", ptr(now.Add(-10*time.Minute)) }, 31.35},
		{"cooking overdue counts as 0, not less", func(f *Facts) { f.Status, f.PaidAt = "ACCEPTED", ptr(now.Add(-time.Hour)) }, 26.35},
		{"ready: no cooking left", func(f *Facts) { f.Status, f.PaidAt = "READY", ptr(now) }, 26.35},
		{"rider at the restaurant", func(f *Facts) { f.Status, f.Rider = "READY", ptr(restaurant) }, 19.5},
		{"rider 1 km from the restaurant", func(f *Facts) { f.Status, f.Rider = "READY", ptr(north(-1)) }, 23.4},
		{"picked up, 1 km from the customer", func(f *Facts) { f.Status, f.Rider = "PICKED_UP", ptr(north(4)) }, 3.9},
		{"picked up, rider position unknown", func(f *Facts) { f.Status = "PICKED_UP" }, 19.5},
		{"delivered", func(f *Facts) { f.Status, f.Rider = "DELIVERED", ptr(north(3)) }, 0},
		{"cancelled", func(f *Facts) { f.Status = "CANCELLED" }, 0},
	} {
		f := base
		c.change(&f)
		if got := Remaining(f, now).Minutes(); got < c.minutes-0.05 || got > c.minutes+0.05 {
			t.Errorf("%s: %.2f minutes, want %.2f", c.name, got, c.minutes)
		}
	}
}

func TestRemainingGrowsWithDistance(t *testing.T) {
	for _, status := range []string{"PLACED", "ACCEPTED", "READY", "PICKED_UP"} {
		previous := time.Duration(-1)
		for km := 0.0; km <= 20; km++ {
			f := Facts{Status: status, PrepMinutes: 15, Restaurant: restaurant, Dropoff: north(km), FreeSlots: 1, TotalSlots: 1}
			if got := Remaining(f, now); got <= previous {
				t.Fatalf("%s: %v km takes %v, no longer than 1 km less (%v)", status, km, got, previous)
			} else {
				previous = got
			}
		}
	}
	// While the rider drives to the customer, the time left must shrink.
	previous := 24 * time.Hour
	for km := 0.0; km <= 5; km += 0.5 {
		f := Facts{Status: "PICKED_UP", Restaurant: restaurant, Dropoff: north(5), Rider: ptr(north(km))}
		if got := Remaining(f, now); got >= previous {
			t.Fatalf("moving closer did not reduce the time: %v then %v", previous, got)
		} else {
			previous = got
		}
	}
}

func TestRiderWait(t *testing.T) {
	for _, c := range []struct {
		name               string
		ahead, free, total int
		want               time.Duration
	}{
		{"a free slot for us", 0, 1, 2, time.Minute},
		{"a free slot even after those ahead", 4, 5, 10, time.Minute},
		{"all full, we are next", 0, 0, 5, 5 * time.Minute},
		{"all full, 9 ahead", 9, 0, 5, 50 * time.Minute},
		{"no riders online", 0, 0, 0, 25 * time.Minute},
	} {
		if got := riderWait(Facts{Ahead: c.ahead, FreeSlots: c.free, TotalSlots: c.total}); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	previous := time.Duration(0)
	for ahead := range 50 {
		got := riderWait(Facts{Ahead: ahead, FreeSlots: 3, TotalSlots: 10})
		if got < previous {
			t.Errorf("%d ahead waits %v, less than with one fewer (%v)", ahead, got, previous)
		}
		previous = got
	}
}
