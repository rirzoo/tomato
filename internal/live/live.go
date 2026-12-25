// Package live tells every API copy that something changed, through Redis.
// A message carries only an ID. Whoever is tracking that order or rider then
// reads the current state, so a lost message can never show wrong data.
package live

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// Channel carries messages such as "order:<id>" and "rider:<id>".
const Channel = "live"

// OrderChanged is called after the transaction commits. The change is saved by
// then, so the message goes out even if the client has hung up. Failure is
// fine: trackers also re-read the order on a timer.
func OrderChanged(ctx context.Context, rdb *redis.Client, orderIDs ...string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, id := range orderIDs {
			pipe.Publish(ctx, Channel, "order:"+id)
		}
		return nil
	})
}

// RiderMoved adds the message to a pipeline that is already saving the position.
func RiderMoved(ctx context.Context, pipe redis.Pipeliner, riderID string) {
	pipe.Publish(ctx, Channel, "rider:"+riderID)
}
