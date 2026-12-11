package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/registry"
	stalesweep "github.com/grishalr/courier-social/internal/stale"
	"github.com/redis/go-redis/v9"
)

func TestSweepPushBody(t *testing.T) {
	n := stalesweep.Notice{Summary: "Dry run: delete 20 account(s)"}
	for i := 0; i < 20; i++ {
		n.Lines = append(n.Lines, "delete did:plc:abcdefghijklmnopqrstuvwx: no device, no one signed in")
	}
	body := sweepPushBody(n)
	if len(body) > sweepPushBudget || !strings.Contains(body, " more") {
		t.Fatalf("%d bytes: %q", len(body), body)
	}
	shown := strings.Count(body, "• ")
	if !strings.HasSuffix(body, fmt.Sprintf("\n+%d more", 20-shown)) {
		t.Fatalf("count off: %q", body)
	}
	// Everything fits: no "more".
	if body := sweepPushBody(stalesweep.Notice{Summary: "s", Lines: []string{"a", "b"}}); body != "s\n• a\n• b" {
		t.Fatalf("%q", body)
	}
}

// Only an admin can approve, only the latest report.
func TestSweepApply(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	ctx := context.Background()
	rdb.HSet(ctx, "user:did:plc:gone", "did", "did:plc:gone", "handle", "gone.test")
	rdb.SAdd(ctx, "watched_dids", "did:plc:gone")
	var sig string
	s := &stalesweep.Sweeper{
		Reg: reg, RDB: rdb, DIDs: reg.GetWatchedDIDs,
		Live:       func(context.Context, string) (map[string]bool, error) { return nil, nil },
		EndSession: func(context.Context, string, string) (bool, error) { return true, nil },
		Notify:     func(n stalesweep.Notice) { sig = n.Sig },
		Enabled:    true, Approve: true,
	}
	if _, err := s.Run(ctx); err != nil || sig == "" {
		t.Fatalf("run: %v, sig %q", err, sig)
	}
	h := sweepApplyHandler(s, []string{"did:plc:admin"})
	call := func(did, body string) int {
		r := httptest.NewRequest("POST", "/admin/sweep/apply", strings.NewReader(body))
		r = r.WithContext(handlers.WithAuthedDID(r.Context(), did))
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}
	if c := call("did:plc:someone", `{"sig":"`+sig+`"}`); c != 403 {
		t.Fatalf("non-admin: %d", c)
	}
	if c := call("did:plc:admin", `{"sig":"old"}`); c != 409 {
		t.Fatalf("stale: %d", c)
	}
	if c := call("did:plc:admin", `{"sig":"`+sig+`"}`); c != 200 {
		t.Fatalf("approve: %d", c)
	}
	if _, err := reg.GetUser(ctx, "did:plc:gone"); err == nil {
		t.Fatal("not deleted")
	}
}
