package progress_test

import (
	"context"
	"testing"
	"time"

	"github.com/rirzoo/tomato/internal/locations"
	"github.com/rirzoo/tomato/internal/progress"
	"github.com/rirzoo/tomato/internal/testkit"
)

// An offer holds a slot. The order it is held for must not see that slot as
// taken, or its ETA would jump up at the moment a rider is found.
func TestOfferDoesNotRaiseTheETA(t *testing.T) {
	k, ctx := testkit.New(t, "progress", 12), context.Background()
	store := locations.NewStore(k.Pool, k.RDB)
	rider := k.Rider(1)
	if err := store.Save(ctx, rider, testkit.Center); err != nil {
		t.Fatal(err)
	}
	order := k.Order(k.Customer(), k.Restaurant(testkit.Center), "READY")
	before, err := progress.Read(ctx, k.Pool, store, order)
	if err != nil {
		t.Fatal(err)
	}
	k.Exec(`UPDATE riders SET slots_in_use = 1 WHERE id = $1`, rider)
	k.Exec(`INSERT INTO offers (order_id, rider_id, offered_at, expires_at) VALUES ($1, $2, now(), now() + interval '30 s')`, order, rider)
	after, err := progress.Read(ctx, k.Pool, store, order)
	if err != nil {
		t.Fatal(err)
	}
	if after.ETA.Sub(*before.ETA) > 5*time.Second {
		t.Errorf("the ETA rose from %v to %v", before.ETA, after.ETA)
	}
}

func TestLateNeedsMoreThanAMinute(t *testing.T) {
	k, ctx := testkit.New(t, "progress", 12), context.Background()
	store := locations.NewStore(k.Pool, k.RDB)
	order := k.Order(k.Customer(), k.Restaurant(testkit.Center), "ACCEPTED")
	p, err := progress.Read(ctx, k.Pool, store, order)
	if err != nil {
		t.Fatal(err)
	}
	for early, want := range map[time.Duration]bool{30 * time.Second: false, 2 * time.Minute: true} {
		k.Exec(`UPDATE orders SET promised_at = $2 WHERE id = $1`, order, p.ETA.Add(-early))
		if got, _ := progress.Read(ctx, k.Pool, store, order); got.Late != want {
			t.Errorf("%v past the promise: want late=%v", early, want)
		}
	}
}
