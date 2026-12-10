package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/grishalr/courier-social/api/handlers"
	stalesweep "github.com/grishalr/courier-social/internal/stale"
)

// sweepPushLines is how many of the report's entries the admins' push
// lists; the rest are counted.
const sweepPushLines = 8

// sweepPushBody is the admins' push: the summary, then what's due, one per
// line (all of it shows when the notification is expanded).
func sweepPushBody(n stalesweep.Notice) string {
	var b strings.Builder
	b.WriteString(n.Summary)
	for i, l := range n.Lines {
		if i == sweepPushLines {
			fmt.Fprintf(&b, "\n+%d more", len(n.Lines)-i)
			break
		}
		b.WriteString("\n• " + l)
	}
	return b.String()
}

// POST /admin/sweep/apply {sig}: an admin approves the stale sweep's report
// from its push. Only what that report had waiting is done, and only if it
// still holds.
func sweepApplyHandler(s *stalesweep.Sweeper, admins []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		did := handlers.AuthedDID(r)
		if did == "" || !slices.Contains(admins, did) {
			http.Error(w, `{"error":"admins only"}`, http.StatusForbidden)
			return
		}
		var req struct {
			Sig string `json:"sig"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil || req.Sig == "" {
			http.Error(w, `{"error":"sig is required"}`, http.StatusBadRequest)
			return
		}
		rep, err := s.Apply(r.Context(), req.Sig)
		switch {
		case errors.Is(err, stalesweep.ErrStale), errors.Is(err, stalesweep.ErrNothing):
			http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusConflict)
			return
		case errors.Is(err, stalesweep.ErrBusy):
			http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusServiceUnavailable)
			return
		case err != nil:
			log.Printf("sweep: apply: %v", err)
			http.Error(w, `{"error":"failed"}`, http.StatusInternalServerError)
			return
		}
		log.Printf("sweep: %s approved %s", did, req.Sig)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"summary": stalesweep.Summary(rep)})
	}
}
