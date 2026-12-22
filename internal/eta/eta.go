// Package eta estimates when an order will arrive. It only does arithmetic:
// no database and no Redis, so every case is easy to test.
package eta

import (
	"math"
	"time"
)

const (
	roadFactor   = 1.3              // roads are longer than a straight line
	speedKmh     = 20.0             // average city speed, stops included
	usualPickup  = 1.5              // km to the restaurant while no rider is known yet
	quickMatch   = time.Minute      // time to find a rider when one is free
	deliveryTime = 25 * time.Minute // how long one delivery keeps a slot busy
)

type Point struct {
	Lat float64 `json:"lat" minimum:"-85" maximum:"85" example:"12.9716"`
	Lng float64 `json:"lng" minimum:"-180" maximum:"180" example:"77.5946"`
}

// DistanceKm is the straight-line distance over the Earth's surface.
func DistanceKm(a, b Point) float64 {
	rad := func(deg float64) float64 { return deg * math.Pi / 180 }
	sinLat := math.Sin(rad(b.Lat-a.Lat) / 2)
	sinLng := math.Sin(rad(b.Lng-a.Lng) / 2)
	h := sinLat*sinLat + math.Cos(rad(a.Lat))*math.Cos(rad(b.Lat))*sinLng*sinLng
	return 2 * 6371 * math.Asin(math.Min(1, math.Sqrt(h)))
}

func travel(km float64) time.Duration {
	return time.Duration(km * roadFactor / speedKmh * float64(time.Hour))
}

// Facts is everything the estimate depends on.
type Facts struct {
	Status      string
	PaidAt      *time.Time
	PrepMinutes int
	Restaurant  Point
	Dropoff     Point
	Rider       *Point // nil until a rider has accepted
	Ahead       int    // orders that have waited longer for a rider
	FreeSlots   int    // room left among online riders
	TotalSlots  int    // all room among online riders
}

// Remaining is the time left until delivery: cooking, then waiting for a
// rider, then the ride. It is 0 once the order is delivered or cancelled.
func Remaining(f Facts, now time.Time) time.Duration {
	toCustomer := travel(DistanceKm(f.Restaurant, f.Dropoff))
	switch f.Status {
	case "DELIVERED", "CANCELLED":
		return 0
	case "PICKED_UP":
		if f.Rider != nil {
			return travel(DistanceKm(*f.Rider, f.Dropoff))
		}
		return toCustomer
	}
	if f.Rider != nil {
		return travel(DistanceKm(*f.Rider, f.Restaurant)) + toCustomer
	}
	return cooking(f, now) + riderWait(f) + travel(usualPickup) + toCustomer
}

func cooking(f Facts, now time.Time) time.Duration {
	prep := time.Duration(f.PrepMinutes) * time.Minute
	switch {
	case f.Status == "READY":
		return 0
	case f.Status == "PLACED" || f.PaidAt == nil:
		return prep
	}
	return max(0, f.PaidAt.Add(prep).Sub(now))
}

// riderWait: with room for everyone ahead, matching takes about a minute.
// Otherwise the orders that don't fit wait for slots to free up, and each slot
// frees up about once per delivery.
func riderWait(f Facts) time.Duration {
	if f.Ahead < f.FreeSlots {
		return quickMatch
	}
	notFitting := f.Ahead - f.FreeSlots + 1
	return deliveryTime * time.Duration(notFitting) / time.Duration(max(1, f.TotalSlots))
}
