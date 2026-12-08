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

// all runs every recent window's catch-up for every user it hasn't run for
// yet (or failed for). One machine at a time.
func (c *catchupRunner) all() {
	ctx := context.Background()
	windows := catchup.Windows(ctx, c.rdb, c.now())
	if len(windows) == 0 {
		return
	}
	token := strconv.FormatInt(time.Now().UnixNano(), 36) + os.Getenv("FLY_MACHINE_ID")
	if !c.rdb.SetNX(ctx, "catchup_run", token, 30*time.Minute).Val() {
		return
	}
	defer releaseScript.Run(ctx, c.rdb, []string{"catchup_run"}, token)
	dids, err := c.reg.GetWatchedDIDs(ctx)
	if err != nil {
		return
	}
	for _, w := range windows {
		for _, did := range dids {
			if _, done := catchup.Found(ctx, c.rdb, w, did); done {
				continue
			}
			uctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			n, err := c.bf.User(uctx, did, w)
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

// handler serves GET /catchup (the recent windows, and what catch-up found
// for the caller) and POST /catchup (run it for the caller now, then the
// same). For the apps' "check for missed activity" (step 12).
func (c *catchupRunner) handler(w http.ResponseWriter, r *http.Request) {
	did := handlers.AuthedDID(r)
	if did == "" {
		http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodPost {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		for _, win := range catchup.Windows(ctx, c.rdb, c.now()) {
			if _, err := c.bf.User(ctx, did, win); err != nil {
				log.Printf("catchup: %s for %s on request: %v", win.ID(), did, err)
			}
		}
		cancel()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"windows": c.report(r.Context(), did)})
}
