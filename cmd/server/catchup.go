package main

// Missed-activity catch-up (step 11): see internal/catchup.

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/catchup"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
)

type catchupRunner struct {
	rdb *redis.Client
	reg *registry.Registry
	bf  *catchup.Backfiller
	now func() time.Time
}

// catchupLock is held while a run goes, extended as it does.
const catchupLock = 10 * time.Minute

// extendScript extends the lock only if it's still this run's.
var extendScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('PEXPIRE', KEYS[1], ARGV[2]) end
return 0
`)

// all runs every recent window's catch-up for every user it hasn't run for
// yet (or failed for). One machine at a time: the lock is extended before
// each user, and a run that has lost it stops. A user someone is already
// checking (they tapped "Check for missed activity") is skipped this time.
func (c *catchupRunner) all() {
	ctx := context.Background()
	windows := catchup.Windows(ctx, c.rdb, c.now())
	if len(windows) == 0 {
		return
	}
	token := runToken()
	if !c.rdb.SetNX(ctx, "catchup_run", token, catchupLock).Val() {
		return
	}
	defer releaseScript.Run(ctx, c.rdb, []string{"catchup_run"}, token)
	dids, err := c.reg.GetWatchedDIDs(ctx)
	if err != nil {
		return
	}
	for _, did := range dids {
		if c.allDone(ctx, did, windows) {
			continue
		}
		if n, _ := extendScript.Run(ctx, c.rdb, []string{"catchup_run"}, token, catchupLock.Milliseconds()).Int(); n != 1 {
			log.Printf("catchup: lost the run lock; stopping")
			return
		}
		if userToken, ok := c.lockUser(ctx, did); ok {
			c.runUser(did, windows, userToken)
		}
	}
}

func runToken() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36) + os.Getenv("FLY_MACHINE_ID")
}

// perWindow limits one user's catch-up for one window.
const perWindow = 2 * time.Minute

func userLockKey(did string) string { return "catchup_user:" + did }

func (c *catchupRunner) allDone(ctx context.Context, did string, windows []catchup.Window) bool {
	for _, w := range windows {
		if _, done := catchup.Found(ctx, c.rdb, w, did); !done {
			return false
		}
	}
	return true
}

// lockUser claims did's catch-up, so a tap and the background run (or two
// taps, or two machines) never run it twice at once.
func (c *catchupRunner) lockUser(ctx context.Context, did string) (string, bool) {
	token := runToken()
	return token, c.rdb.SetNX(ctx, userLockKey(did), token, perWindow+time.Minute).Val()
}

// runUser runs did's windows not done yet, then releases the lock it holds.
// It isn't tied to any request: an app giving up waiting mustn't cut it short.
func (c *catchupRunner) runUser(did string, windows []catchup.Window, token string) {
	ctx := context.Background()
	key := []string{userLockKey(did)}
	defer releaseScript.Run(ctx, c.rdb, key, token)
	for _, w := range windows {
		// Done already: running it again finds nothing new (what it
		// stored is deduplicated) and would overwrite what it found.
		if _, done := catchup.Found(ctx, c.rdb, w, did); done {
			continue
		}
		if n, _ := extendScript.Run(ctx, c.rdb, key, token, (perWindow + time.Minute).Milliseconds()).Int(); n != 1 {
			return
		}
		wctx, cancel := context.WithTimeout(ctx, perWindow)
		n, err := c.bf.User(wctx, did, w)
		cancel()
		if err != nil {
			log.Printf("catchup: %s for %s: %v (will retry)", w.ID(), did, err)
			continue
		}
		if n > 0 {
			log.Printf("catchup: %s: stored %d missed for %s", w.ID(), n, did)
		}
	}
}

type catchupWindow struct {
	From  time.Time `json:"from"`
	To    time.Time `json:"to"`
	Done  bool      `json:"done"`  // catch-up has run for this user
	Found int       `json:"found"` // missed notifications it stored
}

func (c *catchupRunner) report(ctx context.Context, did string) []catchupWindow {
	out := []catchupWindow{}
	for _, w := range catchup.Windows(ctx, c.rdb, c.now()) {
		n, done := catchup.Found(ctx, c.rdb, w, did)
		out = append(out, catchupWindow{From: w.From, To: w.To, Done: done, Found: n})
	}
	return out
}

// handler serves GET /catchup (the recent windows, what catch-up found for
// the caller, and whether it's running for them now) and POST /catchup
// (start it for the caller, then the same, right away). The apps poll GET
// until checking is false. For "check for missed activity" (step 12).
func (c *catchupRunner) handler(w http.ResponseWriter, r *http.Request) {
	did := handlers.AuthedDID(r)
	if did == "" {
		http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodPost {
		windows := catchup.Windows(ctx, c.rdb, c.now())
		if !c.allDone(ctx, did, windows) {
			// Already running (an earlier tap, the background run): it
			// reports the same way, so nothing more to do.
			if token, ok := c.lockUser(ctx, did); ok {
				go c.runUser(did, windows, token)
			}
		}
	}
	checking := c.rdb.Exists(ctx, userLockKey(did)).Val() == 1
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"windows": c.report(ctx, did), "checking": checking})
}
