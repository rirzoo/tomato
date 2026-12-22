// Package locations knows where riders are.
//
// Redis keeps one latest position per rider. While Redis is down, pings go to
// the rider_positions table instead. Reads look at both and use the newest, so
// nothing has to "switch over", even if only one API copy loses Redis.
package locations

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/db"
	"github.com/rirzoo/tomato/internal/eta"
	"github.com/rirzoo/tomato/internal/live"
)

// OfflineAfter is how long a rider can be silent before we stop offering them orders.
const OfflineAfter = 60 * time.Second

const (
	geoKey   = "riders:geo"   // where each rider is
	seenKey  = "riders:seen"  // when each rider last sent a ping
	sinceKey = "riders:since" // when this Redis received its first ping
)

var errRedisDown = errors.New("redis is down")

type Position struct {
	RiderID string
	Point   eta.Point
	SeenAt  time.Time
}

type Nearby struct {
	Position
	DistanceKm float64
}

// Store's read functions take a Querier. Inside a transaction, pass the
// transaction: borrowing a second connection there could leave every request
// holding one connection while waiting for another.
type Store struct {
	pool *pgxpool.Pool
	rdb  *redis.Client
	// After a Redis failure we skip it for a second, so requests don't each
	// wait for their own timeout.
	skipUntil atomic.Int64
}

func NewStore(pool *pgxpool.Pool, rdb *redis.Client) *Store {
	return &Store{pool: pool, rdb: rdb}
}

// redisFailed reports whether err means Redis is unusable, and remembers it.
func (s *Store) redisFailed(ctx context.Context, err error) bool {
	if err == nil || errors.Is(err, redis.Nil) {
		return false
	}
	if ctx.Err() == nil { // not just a client that hung up
		s.skipUntil.Store(time.Now().Add(time.Second).UnixMilli())
	}
	return true
}

func (s *Store) redisSkipped() bool { return time.Now().UnixMilli() < s.skipUntil.Load() }

// Save overwrites the rider's last position.
func (s *Store) Save(ctx context.Context, riderID string, p eta.Point) error {
	now := time.Now()
	if !s.redisSkipped() {
		_, err := s.rdb.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.GeoAdd(ctx, geoKey, &redis.GeoLocation{Name: riderID, Latitude: p.Lat, Longitude: p.Lng})
			pipe.ZAdd(ctx, seenKey, redis.Z{Score: float64(now.UnixMilli()), Member: riderID})
			pipe.SetNX(ctx, sinceKey, now.UnixMilli(), 0)
			live.RiderMoved(ctx, pipe, riderID)
			return nil
		})
		if !s.redisFailed(ctx, err) {
			return nil
		}
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO rider_positions VALUES ($1, $2, $3, $4)
		ON CONFLICT (rider_id) DO UPDATE SET lat = excluded.lat, lng = excluded.lng, seen_at = excluded.seen_at
		WHERE rider_positions.seen_at < excluded.seen_at`, riderID, p.Lat, p.Lng, now)
	return err
}

// Nearest returns online riders within radiusKm, closest first.
func (s *Store) Nearest(ctx context.Context, q db.Querier, from eta.Point, radiusKm float64) ([]Nearby, error) {
	online, err := s.online(ctx, q, func() ([]string, error) {
		return s.rdb.GeoSearch(ctx, geoKey, &redis.GeoSearchQuery{
			Longitude: from.Lng, Latitude: from.Lat, Radius: radiusKm, RadiusUnit: "km",
		}).Result()
	})
	if err != nil {
		return nil, err
	}
	var near []Nearby
	for _, p := range online {
		if d := eta.DistanceKm(from, p.Point); d <= radiusKm {
			near = append(near, Nearby{Position: p, DistanceKm: d})
		}
	}
	slices.SortFunc(near, func(a, b Nearby) int { return cmp.Compare(a.DistanceKm, b.DistanceKm) })
	return near, nil
}

// Online returns every rider seen in the last 60 seconds, by rider ID.
func (s *Store) Online(ctx context.Context, q db.Querier) (map[string]Position, error) {
	return s.online(ctx, q, func() ([]string, error) {
		return s.rdb.ZRangeByScore(ctx, seenKey, &redis.ZRangeBy{
			Min: strconv.FormatInt(time.Now().Add(-OfflineAfter).UnixMilli(), 10), Max: "+inf",
		}).Result()
	})
}

// online merges the riders that find returns from Redis with those in Postgres,
// and drops anyone silent for too long.
func (s *Store) online(ctx context.Context, q db.Querier, find func() ([]string, error)) (map[string]Position, error) {
	backup := map[string]Position{}
	if err := addFromPostgres(ctx, q, backup, `seen_at > $1`, time.Now().Add(-OfflineAfter)); err != nil {
		return nil, err
	}
	found := map[string]Position{}
	if !s.redisSkipped() {
		ids, err := find()
		// Also ask Redis about riders in the backup: Redis may know a newer
		// position for them that find left out.
		ids = slices.AppendSeq(ids, maps.Keys(backup))
		if err == nil && len(ids) > 0 {
			found, err = s.fromRedis(ctx, ids)
		}
		if s.redisFailed(ctx, err) {
			found = map[string]Position{}
		}
	}
	for id, p := range backup {
		if p.SeenAt.After(found[id].SeenAt) {
			found[id] = p
		}
	}
	for id, p := range found {
		if time.Since(p.SeenAt) > OfflineAfter {
			delete(found, id)
		}
	}
	return found, nil
}

// Last returns the latest known position of each rider, however old.
// Riders we know nothing about are missing from the result.
func (s *Store) Last(ctx context.Context, q db.Querier, riderIDs ...string) (map[string]Position, error) {
	found := map[string]Position{}
	if len(riderIDs) == 0 {
		return found, nil
	}
	if !s.redisSkipped() {
		var err error
		if found, err = s.fromRedis(ctx, riderIDs); s.redisFailed(ctx, err) {
			found = map[string]Position{}
		}
	}
	return found, addFromPostgres(ctx, q, found, `rider_id = ANY($1::uuid[])`, riderIDs)
}

// Silent returns which of these riders haven't pinged for 60 seconds. It fails
// while Redis is down or freshly restarted: positions are incomplete then, and
// we would raise false alarms about everyone.
func (s *Store) Silent(ctx context.Context, q db.Querier, riderIDs ...string) ([]string, error) {
	if len(riderIDs) == 0 {
		return nil, nil
	}
	since, err := s.rdb.Get(ctx, sinceKey).Int64()
	if s.redisFailed(ctx, err) || err != nil || time.Since(time.UnixMilli(since)) < OfflineAfter {
		return nil, errRedisDown
	}
	last, err := s.Last(ctx, q, riderIDs...)
	if err != nil {
		return nil, err
	}
	if s.redisSkipped() {
		return nil, errRedisDown
	}
	var silent []string
	for _, id := range riderIDs {
		if p, known := last[id]; !known || time.Since(p.SeenAt) > OfflineAfter {
			silent = append(silent, id)
		}
	}
	return silent, nil
}

func (s *Store) fromRedis(ctx context.Context, ids []string) (map[string]Position, error) {
	pipe := s.rdb.Pipeline()
	places := pipe.GeoPos(ctx, geoKey, ids...)
	seen := pipe.ZMScore(ctx, seenKey, ids...)
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}
	found := make(map[string]Position, len(ids))
	for i, place := range places.Val() {
		if place != nil {
			found[ids[i]] = Position{
				RiderID: ids[i],
				Point:   eta.Point{Lat: place.Latitude, Lng: place.Longitude},
				SeenAt:  time.UnixMilli(int64(seen.Val()[i])),
			}
		}
	}
	return found, nil
}

// addFromPostgres puts backup positions into found where they are newer.
func addFromPostgres(ctx context.Context, q db.Querier, found map[string]Position, where string, arg any) error {
	rows, err := q.Query(ctx, `SELECT rider_id::text, lat, lng, seen_at FROM rider_positions WHERE `+where, arg)
	if err != nil {
		return err
	}
	var p Position
	_, err = pgx.ForEachRow(rows, []any{&p.RiderID, &p.Point.Lat, &p.Point.Lng, &p.SeenAt}, func() error {
		if p.SeenAt.After(found[p.RiderID].SeenAt) {
			found[p.RiderID] = p
		}
		return nil
	})
	return err
}
