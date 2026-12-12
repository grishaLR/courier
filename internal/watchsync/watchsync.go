// Package watchsync keeps every server machine watching the same users.
//
// Registrations and sign-outs reach one machine, which updates the
// watched_dids set in Redis. That machine announces the change on a Redis
// channel so the others apply it at once, and every machine also compares
// its own set with Redis every Interval, since a pub/sub message can be
// missed (a machine reconnecting to Redis, or starting up).
package watchsync

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Channel carries "add <did>" and "remove <did>". An announcement is only a
// prompt to look the DID up in Redis, which decides: so announcements that
// arrive out of order can't leave a machine wrong.
const Channel = "watched_dids:changes"

// Key is the Redis set of watched DIDs (see registry).
const Key = "watched_dids"

// Syncer applies other machines' changes to this one.
type Syncer struct {
	RDB *redis.Client
	// Watching reports whether this machine watches did.
	Watching func(did string) bool
	// Local returns every DID this machine watches.
	Local func() []string
	// Add and Remove change only this machine; they must not publish.
	Add    func(did string)
	Remove func(did string)
	// Interval between full comparisons with Redis. Default 1m.
	Interval time.Duration
}

// Publish announces a change made on this machine. Redis already holds it,
// so a failed publish is only logged: the next comparison catches up.
func Publish(ctx context.Context, rdb *redis.Client, op, did string) {
	if err := rdb.Publish(ctx, Channel, op+" "+did).Err(); err != nil {
		log.Printf("watchsync: publish %s %s: %v", op, did, err)
	}
}

// Run applies announced changes and compares with Redis until ctx is done.
func (s *Syncer) Run(ctx context.Context) {
	sub := s.RDB.Subscribe(ctx, Channel)
	defer sub.Close()
	// Once subscribed, compare straight away: anything registered between
	// loading the watched users at startup and now would otherwise wait for
	// the first tick.
	if _, err := sub.Receive(ctx); err != nil {
		log.Printf("watchsync: subscribe: %v", err)
	}
	s.Reconcile(ctx)
	// go-redis PINGs a quiet subscription every 3 seconds by default: about
	// 29,000 commands a day per machine on a channel that rarely speaks.
	// A minute still notices a dead connection, and the periodic Reconcile
	// below covers anything missed meanwhile.
	msgs := sub.Channel(redis.WithChannelHealthCheckInterval(time.Minute))

	interval := s.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case m, ok := <-msgs:
			if !ok {
				return
			}
			s.apply(ctx, m.Payload)
		case <-t.C:
			s.Reconcile(ctx)
		}
	}
}

func (s *Syncer) apply(ctx context.Context, payload string) {
	op, did, ok := strings.Cut(payload, " ")
	if !ok || (op != "add" && op != "remove") || !strings.HasPrefix(did, "did:") {
		return
	}
	watched, err := s.RDB.SIsMember(ctx, Key, did).Result()
	if err != nil {
		log.Printf("watchsync: look up %s: %v", did, err)
		return // the next comparison catches up
	}
	switch {
	case watched && !s.Watching(did):
		s.Add(did)
	case !watched && s.Watching(did):
		s.Remove(did)
	}
}

// Reconcile makes this machine's set match Redis. Each difference from the
// snapshot is checked again before it's acted on, since a user may have
// registered or signed out here after the snapshot was taken.
func (s *Syncer) Reconcile(ctx context.Context) {
	remote, err := s.RDB.SMembers(ctx, Key).Result()
	if err != nil {
		log.Printf("watchsync: load watched DIDs: %v", err)
		return
	}
	inRedis := make(map[string]bool, len(remote))
	added := 0
	for _, did := range remote {
		inRedis[did] = true
		if s.Watching(did) {
			continue
		}
		if still, err := s.RDB.SIsMember(ctx, Key, did).Result(); err != nil || !still {
			continue
		}
		s.Add(did)
		added++
	}
	removed := 0
	for _, did := range s.Local() {
		if inRedis[did] {
			continue
		}
		still, err := s.RDB.SIsMember(ctx, Key, did).Result()
		if err != nil || still {
			continue
		}
		s.Remove(did)
		removed++
	}
	if added > 0 || removed > 0 {
		log.Printf("watchsync: caught up with Redis: +%d -%d", added, removed)
	}
}
