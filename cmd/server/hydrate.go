package main

// Filling in details a service failed to give when a notification arrived
// (step 9): the notification is stored marked Incomplete; a sweep fills it
// in once the service is back, and POST /notifications/hydrate does it on
// request (the apps' "Load details").

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/hydrator"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/resolver"
	"github.com/redis/go-redis/v9"
)

// The details that can be missing.
const (
	missingProfile = "profile" // who it's from: handle, name, avatar
	missingText    = "text"    // the post or record text
)

const (
	// sweepEvery is how often incomplete notifications are retried.
	sweepEvery = 2 * time.Minute
	// sweepFor is how long after arriving a notification is retried by the
	// sweep; after that only a request fills it in.
	sweepFor = 24 * time.Hour
	// hydrateBudget caps filling in one notification. Nothing waits on a
	// push here, so it's longer than enrichment's.
	hydrateBudget = 5 * time.Second
)

type hydrateDeps struct {
	hyd *hydrator.Hydrator
	lr  *resolver.Resolver
	reg *registry.Registry
}

// storeNotification saves e to did's inbox, noting it for the sweep when
// details are missing.
func storeNotification(reg *registry.Registry, did string, e *EnrichedNotification) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := reg.StoreNotification(ctx, did, e); err != nil {
		log.Printf("store notification for %s: %v", did, err)
		return
	}
	if len(e.Incomplete) > 0 {
		reg.MarkIncomplete(ctx, did)
	}
}

// rehydrate fetches e's missing details again and fills in the ones that
// arrive; what's still missing stays in Incomplete. Details already there
// are kept as they were. It reports whether anything was tried.
func rehydrate(ctx context.Context, d hydrateDeps, e *EnrichedNotification) bool {
	if len(e.Incomplete) == 0 {
		return false
	}
	fresh := enrichNotification(ctx, &classifier.Notification{
		Type:       e.Type,
		FromDID:    e.FromDID,
		ForDID:     e.ForDID,
		Collection: e.Collection,
		URI:        e.URI,
		SubjectURI: e.SubjectURI,
	}, nil, d.hyd, d.lr, d.reg, nil)
	var still []string
	for _, field := range e.Incomplete {
		if slices.Contains(fresh.Incomplete, field) {
			still = append(still, field)
			continue
		}
		switch field {
		case missingProfile:
			e.FromHandle, e.FromName, e.FromAvatar = fresh.FromHandle, fresh.FromName, fresh.FromAvatar
		case missingText:
			// Either may have been the one missing (their words, or what
			// they answered): take what arrived, keep what was there.
			if fresh.SubjectText != "" {
				e.SubjectText = fresh.SubjectText
			}
			if fresh.ContextText != "" {
				e.ContextText = fresh.ContextText
			}
			// A subscription's app comes from the same fetch as its text
			// (the publication's site): take it with the text.
			if e.AppName == "" && fresh.AppName != "" {
				e.AppName, e.AppFavicon = fresh.AppName, fresh.AppFavicon
			}
		}
	}
	if e.DeepLink == "" {
		e.DeepLink = fresh.DeepLink
	}
	e.Incomplete = still
	return true
}

// sweepLockTTL bounds how long a machine that died mid-sweep holds the
// lock; a sweep releases it when it finishes.
const sweepLockTTL = 15 * time.Minute

// releaseScript deletes the lock only if it's still this sweep's.
var releaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0
`)

// sweepIncomplete retries every user's incomplete notifications from the
// last sweepFor. One machine sweeps at a time, holding the lock until it
// finishes.
func sweepIncomplete(rdb *redis.Client, d hydrateDeps) {
	ctx := context.Background()
	token := strconv.FormatInt(time.Now().UnixNano(), 36) + os.Getenv("FLY_MACHINE_ID")
	if !rdb.SetNX(ctx, "hydrate_sweep", token, sweepLockTTL).Val() {
		return
	}
	defer releaseScript.Run(ctx, rdb, []string{"hydrate_sweep"}, token)
	dids, err := d.reg.IncompleteUsers(ctx)
	if err != nil {
		return
	}
	for _, did := range dids {
		sweepUser(ctx, d, did)
	}
}

func sweepUser(ctx context.Context, d hydrateDeps, did string) {
	started := time.Now()
	raws, err := d.reg.GetNotifications(ctx, did)
	if err != nil {
		return
	}
	left, filled := 0, 0
	for _, raw := range raws {
		var e EnrichedNotification
		if json.Unmarshal(raw, &e) != nil || len(e.Incomplete) == 0 {
			continue
		}
		if at, err := time.Parse(time.RFC3339, e.CreatedAt); err != nil || time.Since(at) > sweepFor {
			continue
		}
		before := len(e.Incomplete)
		hctx, cancel := context.WithTimeout(ctx, hydrateBudget)
		rehydrate(hctx, d, &e)
		cancel()
		if len(e.Incomplete) < before {
			if _, err := d.reg.ReplaceNotification(ctx, did, e.URI, &e); err == nil {
				filled++
			}
		}
		if len(e.Incomplete) > 0 {
			left++
		}
	}
	if filled > 0 {
		log.Printf("hydrate: filled in %d notifications for %s (%d still missing details)", filled, did, left)
	}
	if left == 0 {
		// Unless marked again since this read: a notification stored
		// meanwhile keeps its mark.
		d.reg.UnmarkIncomplete(ctx, did, started)
	}
}

// hydrateHandler is POST /notifications/hydrate {"uri": …}: fills in the
// caller's notification with that URI if details are missing, and returns
// it. One that's complete is returned as it is, with nothing fetched.
func hydrateHandler(d hydrateDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		did := handlers.AuthedDID(r)
		if did == "" {
			http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
			return
		}
		var req struct {
			URI  string   `json:"uri"`
			URIs []string `json:"uris"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil ||
			(req.URI == "" && len(req.URIs) == 0) {
			http.Error(w, `{"error":"uri or uris is required"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if len(req.URIs) > 0 {
			if len(req.URIs) > hydrateBatchMax {
				http.Error(w, `{"error":"too many uris"}`, http.StatusBadRequest)
				return
			}
			found, notReached := hydrateMany(r.Context(), d, did, req.URIs)
			json.NewEncoder(w).Encode(hydrateBatchResponse{Notifications: found, NotReached: notReached})
			return
		}
		e, err := hydrateOne(r.Context(), d, did, req.URI, hydrateBudget)
		switch {
		case err != nil:
			http.Error(w, `{"error":"failed to read notifications"}`, http.StatusInternalServerError)
		case e == nil:
			http.Error(w, `{"error":"notification not found"}`, http.StatusNotFound)
		default:
			json.NewEncoder(w).Encode(e)
		}
	}
}

// "Load all details": one request for many rows, so it doesn't use up the
// rate limits; worked through a few at a time, so services that are just
// recovering aren't hit all at once.
const (
	hydrateBatchMax     = 30
	hydrateBatchWorkers = 4
	// Under Android's 10s read timeout, so the answer always arrives.
	hydrateBatchBudget = 7 * time.Second
)

type hydrateBatchResponse struct {
	Notifications []*EnrichedNotification `json:"notifications"`
	// Rows out of time before they were tried: still worth loading, so
	// the apps leave them as they are rather than "still unavailable".
	NotReached []string `json:"notReached,omitempty"`
}

// hydrateMany fills in each of the caller's notifications named, in the
// order given. Unknown ones are left out; ones the budget didn't reach are
// listed in notReached instead.
func hydrateMany(ctx context.Context, d hydrateDeps, did string, uris []string) (found []*EnrichedNotification, notReached []string) {
	ctx, cancel := context.WithTimeout(ctx, hydrateBatchBudget)
	defer cancel()
	out := make([]*EnrichedNotification, len(uris))
	skipped := make([]bool, len(uris))
	next := make(chan int)
	var wg sync.WaitGroup
	for i := 0; i < hydrateBatchWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				if ctx.Err() != nil {
					skipped[i] = true // out of time before trying it
					continue
				}
				out[i], _ = hydrateOne(ctx, d, did, uris[i], hydrateBudget)
			}
		}()
	}
	seen := map[string]bool{}
	for i, u := range uris {
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		next <- i
	}
	close(next)
	wg.Wait()
	found = make([]*EnrichedNotification, 0, len(out))
	for i, e := range out {
		if skipped[i] {
			notReached = append(notReached, uris[i])
		} else if e != nil {
			found = append(found, e)
		}
	}
	return found, notReached
}

// hydrateOne fills in one of the caller's notifications and saves what it
// gained. nil when the caller has no such notification.
func hydrateOne(ctx context.Context, d hydrateDeps, did, uri string, budget time.Duration) (*EnrichedNotification, error) {
	raw, err := d.reg.FindNotification(context.WithoutCancel(ctx), did, uri)
	if err != nil || raw == nil {
		return nil, err
	}
	var e EnrichedNotification
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, err
	}
	before := len(e.Incomplete)
	hctx, cancel := context.WithTimeout(ctx, budget)
	rehydrate(hctx, d, &e)
	cancel()
	if len(e.Incomplete) < before {
		d.reg.ReplaceNotification(context.WithoutCancel(ctx), did, e.URI, &e)
	}
	return &e, nil
}
