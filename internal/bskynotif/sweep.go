package bskynotif

import (
	"context"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultSweepEvery is how often each user with a grant is fetched while no
// stream is up (Fetcher.SweepEvery). Fetches are normally triggered by
// Spacedust or Jetstream events, and each pages back to where the last one
// stopped: an event a stream drops is delivered by the user's next fetch.
// So sweeps run only during an outage, once when it ends (paging back over
// the gap), and once at startup (in case every machine was down).
const DefaultSweepEvery = 5 * time.Minute

// firstSweepAfter is when the first sweep runs after startup.
const firstSweepAfter = 30 * time.Second

// sweepConcurrency bounds fetches in flight during a sweep.
const sweepConcurrency = 4

// grantsKey is a sorted set of the users with a grant, scored by when each
// was last fetched (unix seconds; 0: not yet). A sweep reads who is due in
// one command, instead of asking about every user.
const grantsKey = "bsky_grants"

// roundKey is claimed by the machine that sweeps this round: one claim a
// round, not one per user per machine.
const roundKey = "bsky_sweep_round"

// indexedKey marks that grants from before grantsKey existed were listed.
const indexedKey = "bsky_grants_indexed"

// markFetched records a fetch, so sweeps leave the user alone for a round.
// It also lists the user: a grant saved where the list wasn't kept (an
// older machine, during a deploy) joins it at its first fetch. One deleted
// while this fetch ran may come back; the next sweep that finds it gone
// takes it off.
func (f *Fetcher) markFetched(ctx context.Context, did string) {
	f.grants.rdb.ZAdd(ctx, grantsKey, redis.Z{Score: float64(time.Now().Unix()), Member: did})
}

func (f *Fetcher) sweepEvery() time.Duration {
	if f.SweepEvery > 0 {
		return f.SweepEvery
	}
	return DefaultSweepEvery
}

func (f *Fetcher) sweepTTL() time.Duration {
	every := f.sweepEvery()
	return every - every/10
}

// Sweep fetches every user in dids who has a grant and hasn't been fetched
// for a round. One machine sweeps each round, whichever claims it first.
// Deliveries are deduplicated downstream, so a sweep overlapping a
// triggered fetch only costs a request.
func (f *Fetcher) Sweep(ctx context.Context, dids []string) {
	if f == nil {
		return
	}
	rdb := f.grants.rdb
	claimed, err := rdb.SetNX(ctx, roundKey, "1", f.sweepTTL()).Result()
	if err != nil || !claimed {
		return
	}
	due, err := rdb.ZRangeByScore(ctx, grantsKey, &redis.ZRangeBy{
		Min: "-inf",
		Max: strconv.FormatInt(time.Now().Add(-f.sweepTTL()).Unix(), 10),
	}).Result()
	if err != nil {
		log.Printf("bskynotif: sweep: %v", err)
		return
	}
	here := make(map[string]bool, len(dids))
	for _, did := range dids {
		here[did] = true
	}
	sem := make(chan struct{}, sweepConcurrency)
	var wg sync.WaitGroup
	fetched := 0
	var mu sync.Mutex
	for _, did := range due {
		if ctx.Err() != nil {
			break
		}
		if !here[did] {
			// Not watched: signed out. Off the list, or every outage
			// round would read it again; a fetch lists it again if it's
			// back.
			rdb.ZRem(ctx, grantsKey, did)
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := f.Fetch(fctx, did); err != nil {
				if err == ErrNoGrant {
					rdb.ZRem(ctx, grantsKey, did) // gone: off the list
				} else {
					log.Printf("bskynotif: sweep fetch for %s: %v", did, err)
				}
				return
			}
			mu.Lock()
			fetched++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if fetched > 0 {
		log.Printf("bskynotif: sweep fetched %d users", fetched)
	}
}

// IndexGrants lists grants saved before grantsKey existed, once: a SCAN,
// then a mark so later starts skip it. A failed scan leaves no mark, so
// the next start tries again.
func (g *Grants) IndexGrants(ctx context.Context) error {
	if n, err := g.rdb.Exists(ctx, indexedKey).Result(); err != nil || n > 0 {
		return err
	}
	iter := g.rdb.Scan(ctx, 0, "bsky_grant:*", 500).Iterator()
	listed := 0
	for iter.Next(ctx) {
		did := strings.TrimPrefix(iter.Val(), "bsky_grant:")
		if err := g.rdb.ZAddNX(ctx, grantsKey, redis.Z{Score: 0, Member: did}).Err(); err != nil {
			return err
		}
		listed++
	}
	if err := iter.Err(); err != nil {
		return err
	}
	if listed > 0 {
		log.Printf("bskynotif: listed %d grants", listed)
	}
	return g.rdb.Set(ctx, indexedKey, "1", 0).Err()
}

// RunSweeps sweeps the users dids returns shortly after startup; then,
// checking every SweepEvery, each round while covered says no stream is up,
// and once when one is back. A nil covered sweeps every round.
func (f *Fetcher) RunSweeps(ctx context.Context, dids func() []string, covered func(context.Context) bool) {
	if f == nil {
		return
	}
	if err := f.grants.IndexGrants(ctx); err != nil {
		log.Printf("bskynotif: listing grants: %v", err)
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(firstSweepAfter):
		f.Sweep(ctx, dids())
	}
	t := time.NewTicker(f.sweepEvery())
	defer t.Stop()
	down := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if f.sweepDue(ctx, covered, &down) {
				f.Sweep(ctx, dids())
			}
		}
	}
}

// sweepDue says whether this round sweeps: while no stream is up, and the
// first round after one is back (down tracks the outage between rounds).
func (f *Fetcher) sweepDue(ctx context.Context, covered func(context.Context) bool, down *bool) bool {
	if covered == nil || !covered(ctx) {
		if !*down {
			log.Printf("bskynotif: no stream is up: sweeping every %s", f.sweepEvery())
		}
		*down = true
		return true
	}
	if *down {
		log.Printf("bskynotif: a stream is back: one sweep over the gap")
		*down = false
		return true
	}
	return false
}
