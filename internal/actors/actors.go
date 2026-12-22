// Package actors creates users: test actors for the contest's automated tests,
// and the demo logins from the README.
package actors

import (
	"context"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
)

var center = eta.Point{Lat: 12.9716, Lng: 77.5946} // Bengaluru

// Every test restaurant and the demo restaurant sell these. Prices in rupees.
var (
	dishes = []string{"Masala Dosa", "Paneer Butter Masala", "Chicken Biryani", "Garlic Naan", "Mango Lassi"}
	prices = []int{120, 260, 290, 60, 90}
)

type actorsInput struct {
	Body struct {
		Riders        int        `json:"riders,omitempty" minimum:"0" maximum:"500" default:"0" example:"2"`
		Restaurants   int        `json:"restaurants,omitempty" minimum:"0" maximum:"500" default:"0" example:"1"`
		Customers     int        `json:"customers,omitempty" minimum:"0" maximum:"500" default:"0" example:"1"`
		Near          *eta.Point `json:"near,omitempty" doc:"Restaurants and homes are placed around this point. Central Bengaluru if left out"`
		RiderCapacity int        `json:"rider_capacity,omitempty" minimum:"1" maximum:"20" default:"2"`
	}
}

type actor struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

type riderActor struct {
	ID       string `json:"id"`
	Token    string `json:"token"`
	Capacity int    `json:"capacity"`
}

type actorsOutput struct {
	Body struct {
		Riders      []riderActor `json:"riders"`
		Restaurants []actor      `json:"restaurants"`
		Customers   []actor      `json:"customers"`
	}
}

// Register adds the test endpoint, but only where enabled: it hands out logins
// to anyone who asks.
func Register(api huma.API, pool *pgxpool.Pool, secret string, enabled bool) {
	if !enabled {
		return
	}
	huma.Register(api, huma.Operation{
		OperationID: "create-test-actors", Method: http.MethodPost, Path: "/api/eval/actors",
		Summary: "Create test users and get their tokens", Tags: []string{"Test hooks"},
		Description: "Every restaurant gets a menu: see `GET /api/restaurants/{id}/menu`. Customers have a home, so " +
			"their orders don't need a dropoff. Riders are offline until they send a location.",
	}, func(ctx context.Context, in *actorsInput) (*actorsOutput, error) {
		near := center
		if in.Body.Near != nil {
			near = *in.Body.Near
		}
		var riders, restaurants, customers []string
		err := db.InTx(ctx, pool, func(tx pgx.Tx) (err error) {
			if riders, err = addRiders(ctx, tx, in.Body.Riders, in.Body.RiderCapacity); err != nil {
				return err
			}
			if restaurants, err = addRestaurants(ctx, tx, in.Body.Restaurants, near); err != nil {
				return err
			}
			customers, err = addCustomers(ctx, tx, in.Body.Customers, near)
			return err
		})
		if err != nil {
			return nil, err
		}

		out := &actorsOutput{}
		out.Body.Riders = []riderActor{} // an empty list, not null, when there are none
		riderLogins, err := withTokens(secret, auth.Rider, riders)
		if err != nil {
			return nil, err
		}
		for _, r := range riderLogins {
			out.Body.Riders = append(out.Body.Riders, riderActor{r.ID, r.Token, in.Body.RiderCapacity})
		}
		if out.Body.Restaurants, err = withTokens(secret, auth.Restaurant, restaurants); err != nil {
			return nil, err
		}
		out.Body.Customers, err = withTokens(secret, auth.Customer, customers)
		return out, err
	})
}

func withTokens(secret, role string, ids []string) ([]actor, error) {
	list := []actor{}
	for _, id := range ids {
		token, err := auth.NewToken(secret, auth.User{ID: id, Role: role})
		if err != nil {
			return nil, err
		}
		list = append(list, actor{id, token})
	}
	return list, nil
}

// The functions below add all their rows with one statement per table, because
// one statement per user would be slow for hundreds of users.

func addUsers(ctx context.Context, tx pgx.Tx, role string, count int) ([]string, error) {
	rows, _ := tx.Query(ctx, `
		INSERT INTO users (email, role, name)
		SELECT gen_random_uuid() || '@eval.test', $1::text, 'Test ' || $1::text || ' ' || n FROM generate_series(1, $2::int) n
		RETURNING id::text`, role, count)
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func addRiders(ctx context.Context, tx pgx.Tx, count, capacity int) ([]string, error) {
	ids, err := addUsers(ctx, tx, auth.Rider, count)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO riders (id, capacity) SELECT unnest($1::uuid[]), $2`, ids, capacity)
	return ids, err
}

// randomPoint is SQL for a random lat and lng at most $3 km from ($1, $2). One
// degree of latitude is 111 km; a degree of longitude shrinks towards the poles.
// The point is picked in a square, and dividing by 157 (111 * √2) keeps even
// its corners within the distance.
const randomPoint = `
	LEAST(85, GREATEST(-85, $1::float8 + (random() * 2 - 1) * $3::float8 / 157)),
	LEAST(180, GREATEST(-180, $2::float8 + (random() * 2 - 1) * $3::float8 / 157 / cos(radians($1::float8))))`

func addRestaurants(ctx context.Context, tx pgx.Tx, count int, near eta.Point) ([]string, error) {
	ids, err := addUsers(ctx, tx, auth.Restaurant, count)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO restaurants (id, lat, lng) SELECT id, `+randomPoint+` FROM unnest($4::uuid[]) id`,
		near.Lat, near.Lng, 1, ids)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO menu_items (restaurant_id, name, price)
		SELECT id, dish, price FROM unnest($1::uuid[]) id, unnest($2::text[], $3::int[]) AS menu (dish, price)`,
		ids, dishes, prices)
	return ids, err
}

func addCustomers(ctx context.Context, tx pgx.Tx, count int, near eta.Point) ([]string, error) {
	ids, err := addUsers(ctx, tx, auth.Customer, count)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE users SET (home_lat, home_lng) = ROW (`+randomPoint+`) WHERE id = ANY($4::uuid[])`,
		near.Lat, near.Lng, 3, ids)
	return ids, err
}

// demoID gives demo rows fixed IDs, because the examples in /docs use them.
func demoID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// SeedDemo creates the four demo logins and the demo restaurant's menu. It runs
// on every start: existing rows stay, and only the password is updated.
func SeedDemo(ctx context.Context, pool *pgxpool.Pool, password string) error {
	if password == "" {
		return nil
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	return db.InTx(ctx, pool, func(tx pgx.Tx) error {
		// Several copies may start together; the lock makes them take turns.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(7002)`); err != nil {
			return err
		}
		for i, role := range []string{auth.Customer, auth.Restaurant, auth.Rider, auth.Admin} {
			_, err := tx.Exec(ctx, `
				INSERT INTO users (id, email, password_hash, role, name, home_lat, home_lng)
				VALUES ($1, $2::text || '@tomato.test', $3, $2, 'Demo ' || $2, $4, $5)
				ON CONFLICT (id) DO UPDATE SET password_hash = EXCLUDED.password_hash`,
				demoID(i+1), role, hash, center.Lat+0.015, center.Lng+0.01)
			if err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO restaurants (id, lat, lng) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			demoID(2), center.Lat, center.Lng)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO riders (id, capacity) VALUES ($1, 2) ON CONFLICT DO NOTHING`, demoID(3)); err != nil {
			return err
		}
		for i, dish := range dishes {
			_, err := tx.Exec(ctx, `
				INSERT INTO menu_items (id, restaurant_id, name, price) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
				demoID(11+i), demoID(2), dish, prices[i])
			if err != nil {
				return err
			}
		}
		return nil
	})
}
