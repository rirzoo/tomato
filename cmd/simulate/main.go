// Command simulate plays a busy city against a running Tomato server: customers
// order, a mock provider pays, restaurants cook and riders deliver. It uses only
// the public HTTP API, then checks that the rules that must always hold did hold.
//
//	go run ./cmd/simulate -quick
//
// Exit code: 0 all delivered and no rule broken, 1 a rule was broken,
// 2 no rule was broken but the run could not finish or be checked.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

type config struct {
	url, secret, near, dbURL               string
	orders, riders, restaurants, customers int
	capacity, track                        int
	over, cook, trip, drain, offerTTL      time.Duration
	pingEvery, pollEvery                   time.Duration // changed only by tests
	ignore, kmh                            float64
	seed                                   uint64
}

func main() {
	cfg := config{pollEvery: time.Second}
	flag.StringVar(&cfg.url, "url", "http://127.0.0.1:8080", "server address")
	flag.StringVar(&cfg.secret, "secret", os.Getenv("WEBHOOK_SECRET"), "webhook secret (default: WEBHOOK_SECRET)")
	flag.StringVar(&cfg.near, "near", "", "city centre as lat,lng (default: a random spot, so that runs don't share riders)")
	flag.StringVar(&cfg.dbURL, "db", "", "optional Postgres URL, to check the tables afterwards")
	flag.IntVar(&cfg.orders, "orders", 200, "number of orders")
	flag.IntVar(&cfg.riders, "riders", 100, "number of riders")
	flag.IntVar(&cfg.restaurants, "restaurants", 10, "number of restaurants")
	flag.IntVar(&cfg.customers, "customers", 50, "number of customers")
	flag.IntVar(&cfg.capacity, "capacity", 2, "orders one rider can hold")
	flag.IntVar(&cfg.track, "track", 20, "how many customers follow their orders live")
	flag.DurationVar(&cfg.over, "over", 2*time.Minute, "place the orders evenly over this time")
	flag.DurationVar(&cfg.cook, "cook", 3*time.Second, "pretend cooking time")
	flag.DurationVar(&cfg.trip, "trip", 10*time.Second, "pretend time for one delivery: half to the restaurant, half to the customer")
	flag.Float64Var(&cfg.kmh, "kmh", 0, "ride at this speed to the real restaurants, instead of -trip, so distance matters (needs -db)")
	flag.DurationVar(&cfg.pingEvery, "ping", 5*time.Second, "how often riders send their position")
	flag.DurationVar(&cfg.drain, "drain", 5*time.Minute, "most extra time to finish deliveries")
	flag.DurationVar(&cfg.offerTTL, "offer-ttl", 30*time.Second, "how long the server keeps an offer open")
	flag.Float64Var(&cfg.ignore, "ignore", 0.1, "chance that a rider ignores an offer")
	flag.Uint64Var(&cfg.seed, "seed", 0, "repeat the same random choices (0: new ones)")
	quick := flag.Bool("quick", false, "small run: 30 orders, 15 riders, over 10s")
	flag.Parse()
	if *quick {
		chosen := map[string]bool{}
		flag.Visit(func(f *flag.Flag) { chosen[f.Name] = true })
		for name, value := range map[string]string{"orders": "30", "riders": "15", "over": "10s"} {
			if !chosen[name] {
				flag.Set(name, value)
			}
		}
	}

	// Ctrl+C ends the run early but still prints the report.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	l, err := run(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "simulate:", err)
		os.Exit(2)
	}
	os.Exit(l.report(os.Stdout))
}

type actor struct {
	ID       string `json:"id"`
	Token    string `json:"token"`
	Capacity int    `json:"capacity"`
}

type city struct {
	cfg    config
	http   *client
	ledger *ledger
	centre point
	actors struct {
		Riders      []actor `json:"riders"`
		Restaurants []actor `json:"restaurants"`
		Customers   []actor `json:"customers"`
	}
	menus [][]menuItem     // one per restaurant
	shops map[string]point // where each restaurant is; known only with -kmh
}

func run(ctx context.Context, cfg config) (*ledger, error) {
	if cfg.orders < 1 || cfg.riders < 1 || cfg.restaurants < 1 || cfg.customers < 1 || cfg.capacity < 1 {
		return nil, fmt.Errorf("orders, riders, restaurants, customers and capacity must be at least 1")
	}
	if cfg.over <= 0 || cfg.trip <= 0 {
		return nil, fmt.Errorf("over and trip must be above 0")
	}
	if cfg.secret == "" {
		return nil, fmt.Errorf("set WEBHOOK_SECRET or -secret to the server's webhook secret")
	}
	if cfg.seed == 0 {
		cfg.seed = uint64(time.Now().UnixNano())
	}
	rng := newRand(cfg.seed, 0)
	c := &city{cfg: cfg, ledger: newLedger(cfg.orders)}
	c.http = newClient(cfg.url, c.ledger)
	defer c.http.close()

	// Rides stay within about 3 km, so centres this far apart rarely meet.
	c.centre = point{12.97 + rng.Float64()*0.8 - 0.4, 77.59 + rng.Float64()*0.8 - 0.4}
	if cfg.near != "" {
		if n, err := fmt.Sscanf(cfg.near, "%g,%g", &c.centre.Lat, &c.centre.Lng); n != 2 || err != nil {
			return nil, fmt.Errorf("-near must look like 12.97,77.59")
		}
	}
	if err := c.createActors(ctx); err != nil {
		return nil, err
	}
	if cfg.kmh > 0 {
		var err error
		if c.shops, err = findRestaurants(ctx, cfg.dbURL, c.actors.Restaurants); err != nil {
			return nil, fmt.Errorf("-kmh needs the restaurants' positions from -db: %w", err)
		}
	}
	fmt.Printf("%d orders over %s, %d riders (capacity %d), near %.4f,%.4f, seed %d\n",
		cfg.orders, cfg.over, cfg.riders, cfg.capacity, c.centre.Lat, c.centre.Lng, cfg.seed)

	runCtx, stopRun := context.WithTimeout(ctx, cfg.over+cfg.drain)
	defer stopRun()

	var orders, trackers, riders sync.WaitGroup
	for i := range c.actors.Riders {
		r := c.newRider(i)
		riders.Go(func() { r.pingLoop(runCtx, i) })
		riders.Go(func() { r.workLoop(runCtx) })
	}
	for i := range cfg.orders {
		p := c.plan(rng, i)
		orders.Go(func() { c.playOrder(runCtx, p, &trackers) })
	}
	go c.printProgress(runCtx)

	select {
	case <-c.ledger.allDone:
	case <-runCtx.Done():
	}
	orders.Wait()
	// The last customers should still get to see DELIVERED.
	seen := make(chan struct{})
	go func() { trackers.Wait(); close(seen) }()
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
	case <-runCtx.Done():
	}
	stopRun()
	riders.Wait()
	<-seen

	// Not ctx: the checks also run after Ctrl+C.
	checkCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c.checkFinalStates(checkCtx)
	if cfg.dbURL != "" {
		if err := checkDatabase(checkCtx, cfg.dbURL, c); err != nil {
			c.ledger.dbErr = err
		}
	}
	return c.ledger, nil
}

func (c *city) createActors(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	status, reply, _ := c.http.send(ctx, request{action: "create actors", method: "POST", path: "/api/eval/actors",
		body: toJSON(map[string]any{
			"riders": c.cfg.riders, "restaurants": c.cfg.restaurants, "customers": c.cfg.customers,
			"near": c.centre, "rider_capacity": c.cfg.capacity,
		})})
	if status == 0 {
		return fmt.Errorf("no reply from %s: is the server running?", c.cfg.url)
	}
	if !ok(status) {
		return fmt.Errorf("could not create test actors at %s: status %d %s", c.cfg.url, status, reply)
	}
	if err := json.Unmarshal(reply, &c.actors); err != nil {
		return fmt.Errorf("unexpected reply from /api/eval/actors: %w", err)
	}
	a := c.actors
	if len(a.Riders) != c.cfg.riders || len(a.Restaurants) != c.cfg.restaurants || len(a.Customers) != c.cfg.customers {
		return fmt.Errorf("got %d riders, %d restaurants and %d customers, not the number asked for",
			len(a.Riders), len(a.Restaurants), len(a.Customers))
	}
	for _, r := range a.Restaurants {
		var menu struct {
			Items []menuItem `json:"items"`
		}
		status, reply, _ := c.http.send(ctx, request{action: "read menu", method: "GET",
			path: "/api/restaurants/" + r.ID + "/menu", token: a.Customers[0].Token})
		if err := json.Unmarshal(reply, &menu); !ok(status) || err != nil || len(menu.Items) == 0 {
			return fmt.Errorf("no menu for restaurant %s: status %d %s", r.ID, status, reply)
		}
		c.menus = append(c.menus, menu.Items)
	}
	return nil
}

func (c *city) printProgress(ctx context.Context) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	start := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			placed, delivered := c.ledger.progress()
			fmt.Printf("  %4.0fs  placed %d, delivered %d\n", time.Since(start).Seconds(), placed, delivered)
		}
	}
}

// newRand gives each part of the simulation its own numbers, because one
// generator must not be shared between goroutines.
func newRand(seed, stream uint64) *rand.Rand { return rand.New(rand.NewPCG(seed, stream)) }

// wait returns false if ctx ends first.
func wait(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
