package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// checkDatabase looks for broken rules in the tables themselves. The rules cover
// everything in the database; only the last checks are about this run.
func checkDatabase(ctx context.Context, url string, c *city) error {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	for _, check := range []struct{ rule, problem, sql string }{
		{ruleDouble, "orders with more than one live offer", `
			SELECT count(*) FROM (SELECT order_id FROM offers WHERE status IN ('PENDING', 'ACCEPTED')
			                      GROUP BY order_id HAVING count(*) > 1) AS doubled`},
		{ruleDouble, "orders whose rider is not the one who accepted", `
			SELECT count(*) FROM orders o JOIN offers f ON f.order_id = o.id AND f.status = 'ACCEPTED'
			WHERE o.rider_id IS DISTINCT FROM f.rider_id`},
		{ruleCapacity, "riders with more slots in use than their capacity",
			`SELECT count(*) FROM riders WHERE slots_in_use > capacity`},
		{ruleSlots, "riders whose slots_in_use differs from their offers and orders", `
			SELECT count(*) FROM riders r WHERE slots_in_use <> (
				SELECT count(*) FROM offers f JOIN orders o ON o.id = f.order_id
				WHERE f.rider_id = r.id AND (f.status = 'PENDING'
					OR f.status = 'ACCEPTED' AND o.status NOT IN ('DELIVERED', 'CANCELLED')))`},
		{ruleLost, "ready orders with no rider, no live offer and no place in line", `
			SELECT count(*) FROM orders o WHERE status = 'READY' AND rider_id IS NULL
			AND NOT EXISTS (SELECT FROM offers f WHERE f.order_id = o.id AND f.status IN ('PENDING', 'ACCEPTED'))
			AND NOT EXISTS (SELECT FROM dispatch_jobs j WHERE j.order_id = o.id)`},
		// One second of room: closed_at is written just after the time check.
		{ruleLate, "offers accepted after they expired",
			`SELECT count(*) FROM offers WHERE status = 'ACCEPTED' AND closed_at > expires_at + interval '1 second'`},
	} {
		var n int
		if err := conn.QueryRow(ctx, check.sql).Scan(&n); err != nil {
			return fmt.Errorf("checking for %s: %w", check.problem, err)
		}
		if n > 0 {
			c.ledger.broke(check.rule, "database: %d %s", n, check.problem)
		}
	}

	var orderIDs, customerIDs []string
	for id := range c.ledger.orders {
		orderIDs = append(orderIDs, id)
	}
	for _, customer := range c.actors.Customers {
		customerIDs = append(customerIDs, customer.ID)
	}
	// Our customers are new, so any order we don't know of is an extra one. If
	// placing an order failed for good, though, it may exist without us knowing.
	var extra int
	err = conn.QueryRow(ctx, `SELECT count(*) FROM orders WHERE customer_id = ANY($1::uuid[]) AND NOT id = ANY($2::uuid[])`,
		customerIDs, orderIDs).Scan(&extra)
	if err != nil {
		return err
	}
	if extra > 0 && len(orderIDs) == c.ledger.wanted {
		c.ledger.broke(ruleDuplicate, "database: %d orders that no customer was told about", extra)
	}

	var n int
	var mean, p50, p95, longest *float64
	err = conn.QueryRow(ctx, `
		SELECT count(*), avg(waited), percentile_cont(0.5) WITHIN GROUP (ORDER BY waited),
		       percentile_cont(0.95) WITHIN GROUP (ORDER BY waited), max(waited)
		FROM (SELECT extract(epoch FROM min(f.offered_at) - o.ready_at)::float8 AS waited
		      FROM orders o JOIN offers f ON f.order_id = o.id
		      WHERE o.id = ANY($1::uuid[]) GROUP BY o.id) AS waits`, orderIDs).Scan(&n, &mean, &p50, &p95, &longest)
	if err != nil {
		return err
	}
	if n > 0 {
		c.ledger.dbTimes = fmt.Sprintf("%d orders, average %.3fs, p50 %.3fs, p95 %.3fs, max %.3fs", n, *mean, *p50, *p95, *longest)
	}
	c.ledger.dbChecked = true
	return nil
}

func findRestaurants(ctx context.Context, url string, restaurants []actor) (map[string]point, error) {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	at := map[string]point{}
	for _, r := range restaurants {
		var p point
		if err := conn.QueryRow(ctx, `SELECT lat, lng FROM restaurants WHERE id = $1`, r.ID).Scan(&p.Lat, &p.Lng); err != nil {
			return nil, err
		}
		at[r.ID] = p
	}
	return at, nil
}
