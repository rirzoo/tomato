package dispatch

import (
	"context"
	"log/slog"

	"github.com/rirzoo/tomato/internal/metrics"
)

// brokenRules counts what must never exist, whatever the code did. Locks and
// table constraints prevent these; this checks the result. One statement sees
// one moment in time, so a change that is half done can't look like a problem.
const brokenRules = `
	SELECT 'two_live_offers', count(*) FROM (
		SELECT FROM offers WHERE status IN ('PENDING', 'ACCEPTED') GROUP BY order_id HAVING count(*) > 1) AS doubled
	UNION ALL
	SELECT 'rider_over_capacity', count(*) FROM riders WHERE slots_in_use > capacity
	UNION ALL
	SELECT 'wrong_slot_count', count(*) FROM riders r LEFT JOIN (
		SELECT rider_id, count(*) AS used FROM (
			SELECT rider_id FROM offers WHERE status = 'PENDING'
			UNION ALL
			SELECT rider_id FROM orders WHERE status IN ('READY', 'PICKED_UP') AND rider_id IS NOT NULL) AS held
		GROUP BY rider_id) AS real ON real.rider_id = r.id
	WHERE r.slots_in_use <> COALESCE(real.used, 0)
	UNION ALL
	SELECT 'unpaid_but_moving', count(*) FROM orders WHERE status NOT IN ('PLACED', 'CANCELLED') AND paid_at IS NULL
	UNION ALL
	SELECT 'ready_but_forgotten', count(*) FROM orders o WHERE status = 'READY' AND rider_id IS NULL
		AND NOT EXISTS (SELECT FROM dispatch_jobs j WHERE j.order_id = o.id)
		AND NOT EXISTS (SELECT FROM offers f WHERE f.order_id = o.id AND f.status = 'PENDING')
	UNION ALL
	SELECT 'overdue_offer', count(*) FROM offers
		WHERE status = 'PENDING' AND expires_at < clock_timestamp() - interval '10 seconds'`

// checkRules reports broken rules to the log and the charts. It repairs nothing:
// a person should see what happened first.
func (d *Dispatcher) checkRules(ctx context.Context) error {
	rows, err := d.pool.Query(ctx, brokenRules)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rule string
		var broken int
		if err := rows.Scan(&rule, &broken); err != nil {
			return err
		}
		metrics.BrokenRules.WithLabelValues(rule).Set(float64(broken))
		if broken > 0 {
			slog.Error("a rule is broken", "rule", rule, "count", broken)
		}
	}
	return rows.Err()
}
