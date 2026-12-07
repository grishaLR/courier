// Package pushlimit keeps a burst (a post going viral) from buzzing a
// phone nonstop. Each account gets a few pushes a minute; past that,
// notifications still reach the inbox, and one summary push says how many
// more there were.
package pushlimit

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// PerMinute is how many pushes an account gets in a calendar minute.
	PerMinute = 6
	// summaryDelay is how long held notifications wait before their
	// summary goes out.
	summaryDelay = time.Minute
)

type Limiter struct {
	rdb     *redis.Client
	summary func(did string, held int)
	delay   time.Duration
}

// New returns a limiter that calls summary (once per held burst, from any
// one machine) with the number of notifications it held back.
func New(rdb *redis.Client, summary func(did string, held int)) *Limiter {
	return &Limiter{rdb: rdb, summary: summary, delay: summaryDelay}
}

func countKey(did string, minute int64) string { return fmt.Sprintf("push_count:%s:%d", did, minute) }
func heldKey(did string) string                { return "push_held:" + did }
func pendingKey(did string) string             { return "push_summary:" + did }

// Keys returns every key that may hold state for did.
func Keys(did string) []string {
	m := time.Now().Unix() / 60
	return []string{countKey(did, m), countKey(did, m-1), heldKey(did), pendingKey(did)}
}

// Allow reports whether did may get a push now. If not, the notification
// is counted toward the next summary. Errors allow the push: a missed
// limit beats a lost notification.
func (l *Limiter) Allow(ctx context.Context, did string) bool {
	key := countKey(did, time.Now().Unix()/60)
	n, err := l.rdb.Incr(ctx, key).Result()
	if err != nil {
		return true
	}
	if n == 1 {
		l.rdb.Expire(ctx, key, 2*time.Minute)
	}
	if n <= PerMinute {
		return true
	}
	l.rdb.Incr(ctx, heldKey(did))
	l.rdb.Expire(ctx, heldKey(did), 10*time.Minute)
	// The first machine to hold one schedules the summary.
	if ok, err := l.rdb.SetNX(ctx, pendingKey(did), "1", l.delay+30*time.Second).Result(); err == nil && ok {
		time.AfterFunc(l.delay, func() { l.flush(did) })
	}
	return false
}

func (l *Limiter) flush(did string) {
	ctx := context.Background()
	held, err := l.rdb.GetDel(ctx, heldKey(did)).Int()
	l.rdb.Del(ctx, pendingKey(did))
	if err == nil && held > 0 {
		l.summary(did, held)
	}
}
