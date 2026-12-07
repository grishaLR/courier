package bskynotif

import (
	"context"
	"log"
	"sync"
	"time"
)

// SweepEvery is how often each user with a grant is fetched even when no
// stream has said anything happened. Fetches are normally triggered by
// Spacedust or Jetstream events; the sweep is what still notifies these
// users if every stream is down, or an event never arrives.
var SweepEvery = 5 * time.Minute

// sweepConcurrency bounds fetches in flight during a sweep.
const sweepConcurrency = 4

// sweepKey is set when a user was fetched (by a trigger or a sweep), for a
// little under SweepEvery: while it's set, sweeps skip them, and only one
// machine sweeps each user per round.
func sweepKey(did string) string { return "bsky_sweep:" + did }

// markFetched records a fetch, so sweeps leave the user alone for a round.
func (f *Fetcher) markFetched(ctx context.Context, did string) {
	f.grants.rdb.Set(ctx, sweepKey(did), "1", sweepTTL())
}

func sweepTTL() time.Duration {
	ttl := SweepEvery - SweepEvery/10
	if ttl <= 0 {
		ttl = SweepEvery
	}
	return ttl
}

// Sweep fetches every user in dids who has a grant and hasn't been fetched
// this round, on whichever machine claims them first. Deliveries are
// deduplicated downstream, so a sweep overlapping a triggered fetch only
// costs a request.
func (f *Fetcher) Sweep(ctx context.Context, dids []string) {
	if f == nil {
		return
	}
	sem := make(chan struct{}, sweepConcurrency)
	var wg sync.WaitGroup
	fetched := 0
	var mu sync.Mutex
	for _, did := range dids {
		if ctx.Err() != nil {
			break
		}
		if !f.grants.Has(ctx, did) {
			continue
		}
		claimed, err := f.grants.rdb.SetNX(ctx, sweepKey(did), "1", sweepTTL()).Result()
		if err != nil || !claimed {
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := f.Fetch(fctx, did); err != nil && err != ErrNoGrant {
				log.Printf("bskynotif: sweep fetch for %s: %v", did, err)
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

// RunSweeps sweeps the users dids returns every SweepEvery until ctx is done.
func (f *Fetcher) RunSweeps(ctx context.Context, dids func() []string) {
	if f == nil {
		return
	}
	t := time.NewTicker(SweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f.Sweep(ctx, dids())
		}
	}
}
