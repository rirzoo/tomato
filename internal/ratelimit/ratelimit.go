// Package ratelimit stops one user, or one address guessing passwords, from
// sending too many requests.
package ratelimit

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/redis/go-redis/v9"

	"github.com/rirzoo/tomato/internal/auth"
	"github.com/rirzoo/tomato/internal/web"
)

// Middleware allows perUser requests per window for each logged-in user, and
// perLogin login attempts per window for each IP address. Other endpoints
// without a login, such as the payment webhook, have no limit.
//
// Add it after auth.Middleware, which finds out who the user is. The counts
// live in Redis so that all API copies share them.
func Middleware(api huma.API, rdb *redis.Client, perUser, perLogin int, window time.Duration) func(huma.Context, func(huma.Context)) {
	// After a Redis failure we skip it for a second, so requests don't each
	// wait for their own timeout.
	var skipUntil atomic.Int64

	return func(ctx huma.Context, next func(huma.Context)) {
		var who string
		var limit int
		if user := auth.From(ctx.Context()); user.ID != "" {
			who, limit = "user:"+user.ID, perUser
		} else if ctx.Operation().OperationID == "login" {
			who, limit = "login:"+web.ClientIP(ctx), perLogin
		}
		now := time.Now()
		if who == "" || now.UnixMilli() < skipUntil.Load() {
			next(ctx)
			return
		}

		count, err := hit(ctx.Context(), rdb, who, now, window)
		if err != nil {
			// Taking orders matters more than counting requests, so let it through.
			if ctx.Context().Err() == nil { // not just a client that hung up
				skipUntil.Store(time.Now().Add(time.Second).UnixMilli())
			}
			next(ctx)
			return
		}
		if count > int64(limit) {
			left := window - time.Duration(now.UnixNano()%int64(window))
			seconds := int(left/time.Second) + 1 // rounded up, so a retry never comes too early
			ctx.SetHeader("Retry-After", strconv.Itoa(seconds))
			huma.WriteErr(api, ctx, http.StatusTooManyRequests, fmt.Sprintf("Too many requests. Try again in %d s.", seconds))
			return
		}
		next(ctx)
	}
}

// hit counts one request and returns the total in the current window. Each
// window has its own key, so a new window starts at zero by itself.
func hit(ctx context.Context, rdb *redis.Client, who string, now time.Time, window time.Duration) (int64, error) {
	key := fmt.Sprintf("ratelimit:%s:%d", who, now.UnixNano()/int64(window))
	var count *redis.IntCmd
	// Both commands run together, so no counter is left behind without an expiry.
	_, err := rdb.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		count = pipe.Incr(ctx, key)
		pipe.PExpire(ctx, key, window)
		return nil
	})
	return count.Val(), err
}
