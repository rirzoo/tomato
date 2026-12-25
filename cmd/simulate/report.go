package main

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"time"
)

// report prints the results and returns the exit code. It runs when everything
// has stopped, so it needs no lock.
func (l *ledger) report(w io.Writer) int {
	delivered := l.final["DELIVERED"]
	unknown := l.final["UNKNOWN"] + l.final["MISSING"]
	waiting := len(l.orders) - delivered - unknown - l.final["CANCELLED"]
	fmt.Fprintf(w, "\nORDERS\n  wanted %d, placed %d, delivered %d, still waiting %d, unknown %d\n",
		l.wanted, len(l.orders), delivered, waiting, unknown)
	for _, status := range slices.Sorted(maps.Keys(l.final)) {
		fmt.Fprintf(w, "  %-10s %d\n", status, l.final[status])
	}

	fmt.Fprintf(w, "\nMUST ALWAYS HOLD\n")
	anyBroken := false
	for _, rule := range rules {
		problems := l.broken[rule]
		result := "ok"
		if len(problems) > 0 {
			result, anyBroken = "BROKEN", true
		} else if rule == ruleSlots && !l.dbChecked {
			result = "not checked"
		}
		fmt.Fprintf(w, "  %-45s %4d  %s\n", rule, len(problems), result)
		for _, p := range problems[:min(5, len(problems))] {
			fmt.Fprintf(w, "      %s\n", p)
		}
	}
	switch {
	case l.dbErr != nil:
		fmt.Fprintf(w, "  The database could not be checked: %v\n", l.dbErr)
	case l.dbChecked:
		fmt.Fprintf(w, "  Checked in the replies and in the database tables.\n")
	default:
		fmt.Fprintf(w, "  Checked in the replies only. Add -db to check the tables too.\n")
	}

	fmt.Fprintf(w, "\nTRIED ON PURPOSE\n")
	for _, what := range []string{"orders sent twice", "accepts sent twice", "repeated webhooks", "forged webhooks",
		"offers ignored", "late accepts tried"} {
		fmt.Fprintf(w, "  %-20s %d\n", what, l.counts[what])
	}

	fmt.Fprintf(w, "\nLATENCY, measured here       count      p50      p95      max\n")
	row := func(action, note string) {
		if len(l.times[action]) == 0 {
			fmt.Fprintf(w, "  %-24s %7d        -        -        -  %s\n", action, 0, note)
			return
		}
		s := sorted(l.times[action])
		fmt.Fprintf(w, "  %-24s %7d %8s %8s %8s  %s\n", action, len(s),
			short(percentile(s, 0.5)), short(percentile(s, 0.95)), short(s[len(s)-1]), note)
	}
	row("ping", "")
	row("place order", "")
	row("accept", "")
	row("READY to offer", "riders look once a second, which adds up to 1s")
	row("ping to customer", "from sending a ping to its position reaching the customer")
	if l.dbTimes != "" {
		fmt.Fprintf(w, "  READY to first offer, by the server's clock: %s\n", l.dbTimes)
	}
	fmt.Fprintf(w, "  READY to offer includes waiting for a free rider.\n")

	fmt.Fprintf(w, "\nLIVE TRACKING\n  %d updates on %d streams, %d saw the order end, %d streams broke\n",
		l.counts["updates"], l.counts["streams"], l.counts["streams that saw DELIVERED"], l.counts["streams broken"])
	if len(l.times["tracking gap"]) > 0 {
		row("tracking gap", "from a break to the next update")
	}

	fmt.Fprintf(w, "\nERRORS\n  %d server errors (5xx) and %d without a reply, out of %d requests\n",
		l.counts["5xx"], l.counts["no reply"], l.counts["requests"]+l.counts["no reply"])
	for _, what := range slices.Sorted(maps.Keys(l.failures)) {
		fmt.Fprintf(w, "  %5d  %s\n", l.failures[what], what)
	}
	if n := l.counts["accepts refused"]; n > 0 {
		fmt.Fprintf(w, "  %5d  accepts refused, because the offer had just ended\n", n)
	}
	if n := l.counts["offers for orders of another run"]; n > 0 {
		fmt.Fprintf(w, "  %5d  offers for orders of another run (left to expire)\n", n)
	}

	switch {
	case anyBroken:
		fmt.Fprintf(w, "\nRESULT: FAILED, a rule that must always hold was broken\n")
		return 1
	case delivered < l.wanted:
		fmt.Fprintf(w, "\nRESULT: INCOMPLETE, no rule was broken but only %d of %d orders were delivered\n", delivered, l.wanted)
		return 2
	case l.dbErr != nil:
		fmt.Fprintf(w, "\nRESULT: INCOMPLETE, all orders were delivered but the database was not checked\n")
		return 2
	}
	fmt.Fprintf(w, "\nRESULT: PASSED\n")
	return 0
}

func short(d time.Duration) string {
	if d >= time.Second {
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
	return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000)
}
