// Package tracking shows customers their order live: status, rider and ETA.
//
// Each API process listens to Redis once and passes the news on to its own open
// streams. News is only a nudge that something changed. The stream then reads
// the current state itself, so a lost or repeated nudge does no harm.
package tracking

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/live"
	"github.com/rirzoo/tomato/internal/locations"
)

// nudge wakes one stream. It has room for one message: a second nudge before
// the stream wakes up adds nothing, because the stream reads the latest state.
type nudge chan struct{}

func (n nudge) send() {
	select {
	case n <- struct{}{}:
	default: // one is already waiting, so don't block
	}
}

type Hub struct {
	pool  *pgxpool.Pool
	rdb   *redis.Client
	store *locations.Store

	mu       sync.Mutex
	watchers map[string]map[nudge]bool // "order:<id>" or "rider:<id>" -> streams that care

	open      atomic.Int64
	connected atomic.Bool   // is the Redis subscription working?
	stopped   chan struct{} // closed when the server shuts down

	// Fields rather than constants so that tests can shorten them.
	refresh     time.Duration // re-read this often even without a nudge
	refreshDown time.Duration // the same, while Redis can't nudge us
	heartbeat   time.Duration
	retry       time.Duration // wait before subscribing again
}

func New(pool *pgxpool.Pool, rdb *redis.Client, store *locations.Store) *Hub {
	return &Hub{
		pool: pool, rdb: rdb, store: store,
		watchers:    map[string]map[nudge]bool{},
		stopped:     make(chan struct{}),
		refresh:     10 * time.Second,
		refreshDown: 3 * time.Second,
		heartbeat:   15 * time.Second,
		retry:       time.Second,
	}
}

// Open is the number of customers watching right now.
func (h *Hub) Open() int { return int(h.open.Load()) }

// Run listens to Redis until ctx is done, then ends every open stream.
// Call it once.
func (h *Hub) Run(ctx context.Context) {
	defer close(h.stopped)
	for ctx.Err() == nil {
		err := h.listen(ctx)
		if ctx.Err() != nil {
			return
		}
		if h.connected.Swap(false) {
			slog.Warn("tracking lost Redis, reading on a timer instead", "error", err)
			h.nudgeAll() // so that every stream switches to the faster timer now
		}
		select {
		case <-ctx.Done():
		case <-time.After(h.retry):
		}
	}
}

// listen returns when the subscription breaks or ctx is done.
func (h *Hub) listen(ctx context.Context) error {
	sub := h.rdb.Subscribe(ctx, live.Channel)
	defer sub.Close()
	// Waiting for a message ignores ctx, so close the connection to stop it.
	defer context.AfterFunc(ctx, func() { sub.Close() })()

	if _, err := sub.Receive(ctx); err != nil { // the reply to our subscribe
		return err
	}
	h.connected.Store(true)
	h.nudgeAll() // we may have missed changes while we weren't listening
	for {
		msg, err := sub.ReceiveMessage(ctx)
		if err != nil {
			return err
		}
		h.nudge(msg.Payload)
	}
}

func (h *Hub) watch(topic string, n nudge) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watchers[topic] == nil {
		h.watchers[topic] = map[nudge]bool{}
	}
	h.watchers[topic][n] = true
}

func (h *Hub) unwatch(topic string, n nudge) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.watchers[topic], n)
	if len(h.watchers[topic]) == 0 {
		delete(h.watchers, topic)
	}
}

func (h *Hub) nudge(topic string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for n := range h.watchers[topic] {
		n.send()
	}
}

func (h *Hub) nudgeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, streams := range h.watchers {
		for n := range streams {
			n.send()
		}
	}
}
