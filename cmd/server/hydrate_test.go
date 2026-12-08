package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/hydrator"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// An AppView that's down, then back.
func flakyAppView(t *testing.T) (*httptest.Server, *atomic.Bool) {
	var down atomic.Bool
	down.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"did": "did:plc:them", "handle": "alice.test", "displayName": "Alice"})
	}))
	t.Cleanup(srv.Close)
	return srv, &down
}

func hydrateSetup(t *testing.T) (hydrateDeps, *redis.Client, *atomic.Bool) {
	srv, down := flakyAppView(t)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	// Breakers off in effect: a test's failures shouldn't hold one open.
	services := svc.New(svc.Config{HTTP: srv.Client(), FailuresToOpen: 1000})
	hyd := hydrator.New(rdb, srv.URL, services)
	hyd.SlingshotURL = "" // no fallback: the profile is just missing
	return hydrateDeps{hyd: hyd, reg: registry.New(rdb)}, rdb, down
}

func like() *classifier.Notification {
	return &classifier.Notification{
		Type: classifier.Like, FromDID: "did:plc:them", ForDID: "did:plc:me",
		Collection: "app.bsky.feed.like", URI: "at://did:plc:them/app.bsky.feed.like/1",
	}
}

func TestMissingProfileIsMarkedThenFilledBySweep(t *testing.T) {
	d, rdb, down := hydrateSetup(t)
	e := enrichNotification(context.Background(), like(), nil, d.hyd, nil, nil, nil)
	if len(e.Incomplete) != 1 || e.Incomplete[0] != missingProfile {
		t.Fatalf("incomplete %v, want profile", e.Incomplete)
	}
	if _, body := formatPush(e); !strings.HasPrefix(body, "Someone liked") {
		t.Fatalf("push %q", body)
	}
	storeNotification(d.reg, "did:plc:me", e)

	// Still down: nothing changes, and the user stays marked.
	sweepIncomplete(rdb, d)
	if users, _ := d.reg.IncompleteUsers(context.Background()); len(users) != 1 {
		t.Fatalf("marked users %v", users)
	}

	// The first sweep released its lock when it finished.
	if rdb.Exists(context.Background(), "hydrate_sweep").Val() != 0 {
		t.Fatal("sweep lock held after the sweep")
	}
	down.Store(false)
	sweepIncomplete(rdb, d)
	raw, _ := d.reg.FindNotification(context.Background(), "did:plc:me", e.URI)
	var got EnrichedNotification
	json.Unmarshal(raw, &got)
	if got.FromName != "Alice" || got.FromHandle != "alice.test" || len(got.Incomplete) != 0 {
		t.Fatalf("after recovery: %+v", got)
	}
	if users, _ := d.reg.IncompleteUsers(context.Background()); len(users) != 0 {
		t.Fatalf("still marked: %v", users)
	}
}

// A profile that's gone (a 4xx is Bluesky's answer) isn't missing.
func TestGoneProfileIsNotMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"AccountTakedown"}`, http.StatusBadRequest)
	}))
	defer srv.Close()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	hyd := hydrator.New(rdb, srv.URL, svc.New(svc.Config{HTTP: srv.Client()}))
	if e := enrichNotification(context.Background(), like(), nil, hyd, nil, nil, nil); len(e.Incomplete) != 0 {
		t.Fatalf("incomplete %v for a taken-down profile", e.Incomplete)
	}
}

func TestHydrateEndpoint(t *testing.T) {
	d, _, down := hydrateSetup(t)
	e := enrichNotification(context.Background(), like(), nil, d.hyd, nil, nil, nil)
	storeNotification(d.reg, "did:plc:me", e)
	h := hydrateHandler(d)
	call := func(did, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/notifications/hydrate", strings.NewReader(body))
		if did != "" {
			r = r.WithContext(handlers.WithAuthedDID(r.Context(), did))
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	if w := call("", `{"uri":"x"}`); w.Code != 401 {
		t.Fatalf("unauthenticated: %d", w.Code)
	}
	if w := call("did:plc:me", `{}`); w.Code != 400 {
		t.Fatalf("no uri: %d", w.Code)
	}
	if w := call("did:plc:me", `{"uri":"at://nope"}`); w.Code != 404 {
		t.Fatalf("unknown: %d", w.Code)
	}
	// Someone else's notification isn't found.
	if w := call("did:plc:other", `{"uri":"`+e.URI+`"}`); w.Code != 404 {
		t.Fatalf("other user's: %d", w.Code)
	}
	// Still down: returned as it is, still incomplete.
	w := call("did:plc:me", `{"uri":"`+e.URI+`"}`)
	var got EnrichedNotification
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != 200 || len(got.Incomplete) != 1 {
		t.Fatalf("down: %d %s", w.Code, w.Body)
	}
	down.Store(false)
	w = call("did:plc:me", `{"uri":"`+e.URI+`"}`)
	got = EnrichedNotification{}
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != 200 || got.FromName != "Alice" || len(got.Incomplete) != 0 {
		t.Fatalf("back: %d %s", w.Code, w.Body)
	}
	raw, _ := d.reg.FindNotification(context.Background(), "did:plc:me", e.URI)
	if !strings.Contains(string(raw), "Alice") {
		t.Fatalf("not saved: %s", raw)
	}
}

// "Load all details" is one request: the caller's rows come back filled
// in, in order; unknown, repeated and other users' rows are left out.
func TestHydrateBatch(t *testing.T) {
	d, _, down := hydrateSetup(t)
	first := enrichNotification(context.Background(), like(), nil, d.hyd, nil, nil, nil)
	second := *first
	second.URI += "2"
	storeNotification(d.reg, "did:plc:me", first)
	storeNotification(d.reg, "did:plc:me", &second)
	storeNotification(d.reg, "did:plc:other", &EnrichedNotification{Type: "like", URI: "at://theirs", ForDID: "did:plc:other"})
	down.Store(false)
	h := hydrateHandler(d)
	call := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/notifications/hydrate", strings.NewReader(body))
		r = r.WithContext(handlers.WithAuthedDID(r.Context(), "did:plc:me"))
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	w := call(`{"uris":["` + second.URI + `","at://nope","at://theirs","` + first.URI + `","` + second.URI + `"]}`)
	var got struct{ Notifications []EnrichedNotification }
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != 200 || len(got.Notifications) != 2 ||
		got.Notifications[0].URI != second.URI || got.Notifications[1].URI != first.URI {
		t.Fatalf("batch: %d %s", w.Code, w.Body)
	}
	for _, n := range got.Notifications {
		if n.FromName != "Alice" || len(n.Incomplete) != 0 {
			t.Fatalf("not filled in: %+v", n)
		}
	}
	many := `{"uris":[` + strings.Repeat(`"at://x",`, hydrateBatchMax) + `"at://x"]}`
	if w := call(many); w.Code != 400 {
		t.Fatalf("over the cap: %d", w.Code)
	}
}

// Rows the batch had no time for are listed, not returned as tried: the
// apps keep offering them. And the answer must beat Android's 10s timeout.
func TestHydrateBatchNotReached(t *testing.T) {
	if hydrateBatchBudget >= 9*time.Second {
		t.Fatalf("batch budget %v leaves no room under Android's 10s read timeout", hydrateBatchBudget)
	}
	d, _, _ := hydrateSetup(t)
	e := enrichNotification(context.Background(), like(), nil, d.hyd, nil, nil, nil)
	storeNotification(d.reg, "did:plc:me", e)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // out of time before any is tried
	found, notReached := hydrateMany(ctx, d, "did:plc:me", []string{e.URI, "at://nope"})
	if len(found) != 0 || len(notReached) != 2 || notReached[0] != e.URI {
		t.Fatalf("found %d, notReached %v", len(found), notReached)
	}
}
