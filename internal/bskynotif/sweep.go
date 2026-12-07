package bskynotif

import (
	"context"
	"log"
	"sync"
	"time"
)

// DefaultSweepEvery is how often each user with a grant is fetched even
// when no stream has said anything happened (Fetcher.SweepEvery). Fetches
// are normally triggered by Spacedust or Jetstream events; the sweep is what
// still notifies these users if every stream is down, or an event never
// arrives.
const DefaultSweepEvery = 5 * time.Minute

// firstSweepAfter is when the first sweep runs after startup.
const firstSweepAfter = 30 * time.Second

// sweepConcurrency bounds fetches in flight during a sweep.
const sweepConcurrency = 4

// sweepKey is set when a user was fetched (by a trigger or a sweep), for a
// little under SweepEvery: while it's set, sweeps skip them, and only one
// machine sweeps each user per round.
func sweepKey(did string) string { return "bsky_sweep:" + did }

// markFetched records a fetch, so sweeps leave the user alone for a round.
func (f *Fetcher) markFetched(ctx context.Context, did string) {
	f.grants.rdb.Set(ctx, sweepKey(did), "1", f.sweepTTL())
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
		claimed, err := f.grants.rdb.SetNX(ctx, sweepKey(did), "1", f.sweepTTL()).Result()
		if err != nil || !claimed {
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := f.Fetch(fctx, did); err != nil {
				if err != ErrNoGrant {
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

// RunSweeps sweeps the users dids returns shortly after startup, then every
// SweepEvery, until ctx is done.
func (f *Fetcher) RunSweeps(ctx context.Context, dids func() []string) {
	if f == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(firstSweepAfter):
		f.Sweep(ctx, dids())
	}
	t := time.NewTicker(f.sweepEvery())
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
