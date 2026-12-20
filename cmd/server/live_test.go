package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/jetstream"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/resolver"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

const (
	streamer = "did:plc:streamer"
	mutual   = "did:plc:mutual"   // they follow each other
	follower = "did:plc:follower" // follows the streamer only
	followed = "did:plc:followed" // the streamer follows them only
	added    = "did:plc:added"    // added the streamer by hand
	nobody   = "did:plc:nobody"
)

type liveRig struct {
	w    *liveWatcher
	reg  *registry.Registry
	mr   *miniredis.Miniredis
	rdb  *redis.Client
	down atomic.Bool
	mu   sync.Mutex
	told []string
	// latest is what the streamer's repo lists.
	latest string
}

func newLiveRig(t *testing.T) *liveRig {
	t.Helper()
	rig := &liveRig{mr: miniredis.RunT(t)}
	follows := map[string]bool{ // "who>whom"
		mutual + ">" + streamer: true, streamer + ">" + mutual: true,
		follower + ">" + streamer: true, streamer + ">" + followed: true,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rig.down.Load() {
			w.WriteHeader(400)
			return
		}
		q := r.URL.Query()
		if strings.HasSuffix(r.URL.Path, "listRecords") {
			w.Write([]byte(`{"records":[` + rig.latest + `]}`))
			return
		}
		if len(q["others"]) > statusOthers {
			t.Errorf("asked about %d at once", len(q["others"]))
		}
		rels := []any{}
		for _, o := range q["others"] {
			rel := map[string]string{"did": o}
			if follows[q.Get("actor")+">"+o] {
				rel["following"] = "at://f"
			}
			if follows[o+">"+q.Get("actor")] {
				rel["followedBy"] = "at://f"
			}
			rels = append(rels, rel)
		}
		json.NewEncoder(w).Encode(map[string]any{"relationships": rels})
	}))
	t.Cleanup(srv.Close)
	rig.rdb = redis.NewClient(&redis.Options{Addr: rig.mr.Addr()})
	rig.reg = registry.New(rig.rdb)
	users := []string{mutual, follower, followed, added, nobody, streamer}
	rig.w = newLiveWatcher(svc.New(svc.Config{HTTP: srv.Client()}), srv.URL, rig.reg,
		func() []string { return users }, func(context.Context, string) string { return srv.URL },
		func(n *classifier.Notification) {
			rig.mu.Lock()
			defer rig.mu.Unlock()
			rig.told = append(rig.told, n.ForDID)
		})
	return rig
}

// send hands the watcher an event, does its work, and says who was told.
func (r *liveRig) send(op, record string) []string {
	r.told = nil
	r.w.onEvent(&jetstream.Event{Did: streamer, Commit: &jetstream.Commit{
		Operation: op, Collection: resolver.LiveCollection, RKey: "3n1", Record: json.RawMessage(record)}})
	for len(r.w.queue) > 0 {
		r.w.do(context.Background(), <-r.w.queue)
	}
	slices.Sort(r.told)
	return r.told
}

func wantTold(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s: told %v, want %v", what, got, want)
	}
}

const onAir = `{"title":"Hello","createdAt":"2026-12-20T15:00:00Z","notificationSettings":{"pushNotification":true}}`

func TestLiveWhoIsTold(t *testing.T) {
	r := newLiveRig(t)
	ctx := context.Background()
	wantTold(t, "nothing chosen", r.send("create", onAir))

	everyone := []string{mutual, follower, followed, nobody, streamer}
	for _, u := range everyone {
		r.reg.SetLiveLevel(ctx, u, registry.LiveFollows)
	}
	r.reg.AddLivePerson(ctx, added, streamer) // its level stays off
	wantTold(t, "follows", r.send("create", onAir), mutual, follower, added)
	for _, u := range everyone {
		r.reg.SetLiveLevel(ctx, u, registry.LiveMutuals)
	}
	wantTold(t, "mutuals", r.send("create", onAir), mutual, added)

	wantTold(t, "a heartbeat", r.send("update", onAir))
	wantTold(t, "already over", r.send("create", `{"title":"x","endedAt":"2026-12-20T15:00:00Z"}`))
	wantTold(t, "setting left out", r.send("create", `{"title":"x"}`), mutual, added)

	// Stream.place switched off in Your Apps: nothing, even for added people.
	r.reg.SetAppPreferences(ctx, added, map[string]bool{"place.stream": false})
	wantTold(t, "app off", r.send("create", onAir), mutual)

	r.reg.RemoveLivePerson(ctx, added, streamer)
	r.reg.SetAppPreferences(ctx, added, map[string]bool{"place.stream": true})
	wantTold(t, "removed", r.send("create", onAir), mutual)
}

// A streamer who asks for no notifications gets none sent, to anyone, and
// the settings say so until a stream of theirs doesn't ask.
func TestLivePushOff(t *testing.T) {
	r := newLiveRig(t)
	ctx := context.Background()
	const quiet = `{"title":"x","notificationSettings":{"pushNotification":false}}`
	r.reg.AddLivePerson(ctx, added, streamer)
	r.reg.SetLiveLevel(ctx, follower, registry.LiveFollows)
	wantTold(t, "asked for none", r.send("create", quiet))
	if off, _ := r.reg.IsLivePushOff(ctx, streamer); !off {
		t.Error("not remembered")
	}
	for _, c := range []struct {
		who, level string
		want       int
	}{{follower, registry.LiveFollows, 1}, {follower, registry.LiveMutuals, 0}, {mutual, registry.LiveMutuals, 1},
		{followed, registry.LiveFollows, 0}, {mutual, registry.LiveOff, 0}, {streamer, registry.LiveFollows, 0}} {
		if got := r.w.quietFollows(ctx, c.who, c.level); len(got) != c.want {
			t.Errorf("%s at %s: %v", c.who, c.level, got)
		}
	}
	// Changed mid-stream: the note goes, but it isn't news.
	wantTold(t, "switched on mid-stream", r.send("update", onAir))
	if off, _ := r.reg.IsLivePushOff(ctx, streamer); off {
		t.Error("still remembered")
	}
}

// The AppView failing delays people it was asked about; nobody is told twice.
func TestLiveRetry(t *testing.T) {
	old := liveRetry
	liveRetry = []time.Duration{time.Millisecond}
	defer func() { liveRetry = old }()
	r := newLiveRig(t)
	ctx := context.Background()
	r.reg.AddLivePerson(ctx, added, streamer)
	r.reg.SetLiveLevel(ctx, follower, registry.LiveFollows)
	r.down.Store(true)
	wantTold(t, "AppView down", r.send("create", onAir), added)
	r.down.Store(false)
	r.told = nil
	select {
	case j := <-r.w.queue:
		r.w.do(ctx, j)
	case <-time.After(5 * time.Second):
		t.Fatal("no retry")
	}
	wantTold(t, "retry", r.told, follower)
}

func TestLiveCooldown(t *testing.T) {
	r := newLiveRig(t)
	ctx := context.Background()
	allowed := func(did, who string) bool { return livePushAllowed(ctx, r.rdb, did, who) }
	if !allowed(added, streamer) || allowed(added, streamer) {
		t.Error("want one push")
	}
	if !allowed(mutual, streamer) || !allowed(added, "did:plc:other") {
		t.Error("held back another person's, or another streamer's")
	}
	r.mr.FastForward(liveCooldown + time.Second)
	if !allowed(added, streamer) {
		t.Error("held back after the cool-off")
	}
}

// Adding someone reads their latest stream, so the answer says whether
// they ask for no notifications even if Courier never saw them stream.
func TestLiveAddChecksLatest(t *testing.T) {
	r := newLiveRig(t)
	ctx := context.Background()
	r.latest = `{"value":{"title":"x","notificationSettings":{"pushNotification":false}}}`
	r.w.checkLatest(ctx, streamer)
	if off, _ := r.reg.IsLivePushOff(ctx, streamer); !off {
		t.Error("not noticed")
	}
	r.latest = ""
	r.w.checkLatest(ctx, streamer) // never streamed: nothing learned
	r.down.Store(true)
	r.w.checkLatest(ctx, streamer) // nor when the repo can't be read
	if off, _ := r.reg.IsLivePushOff(ctx, streamer); !off {
		t.Error("forgotten")
	}
}

func TestLiveStore(t *testing.T) {
	r := newLiveRig(t)
	ctx := context.Background()
	if err := r.reg.SetLiveLevel(ctx, added, "all"); !errors.Is(err, registry.ErrBadLiveLevel) {
		t.Errorf("bad level: %v", err)
	}
	for i := range registry.MaxLivePeople {
		if err := r.reg.AddLivePerson(ctx, added, "did:plc:p"+strings.Repeat("x", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.reg.AddLivePerson(ctx, added, streamer); !errors.Is(err, registry.ErrTooManyLivePeople) {
		t.Errorf("one too many: %v", err)
	}
	if err := r.reg.AddLivePerson(ctx, added, "did:plc:p"); err != nil {
		t.Errorf("someone already there: %v", err)
	}
	// Signing out deletes both.
	r.reg.SetLiveLevel(ctx, added, registry.LiveFollows)
	if err := r.reg.Unregister(ctx, added); err != nil {
		t.Fatal(err)
	}
	people, _ := r.reg.LivePeople(ctx, added)
	if level, _ := r.reg.LiveLevel(ctx, added); level != registry.LiveOff || len(people) != 0 {
		t.Errorf("left after signing out: %s %v", level, people)
	}
}

func TestLivePush(t *testing.T) {
	r := newLiveRig(t)
	e := enrichNotification(context.Background(), &classifier.Notification{
		Type: classifier.Live, FromDID: streamer, ForDID: added, Collection: resolver.LiveCollection,
		URI: "at://" + streamer + "/" + resolver.LiveCollection + "/3n1", Record: json.RawMessage(onAir),
	}, nil, nil, resolver.New(r.rdb, svc.New(svc.Config{})), r.reg, nil)
	if e.SubjectText != "Hello" || e.DeepLink != "https://stream.place/"+streamer {
		t.Errorf("got %+v", e)
	}
	title, body := formatPush(&EnrichedNotification{Type: classifier.Live, FromName: "Alice", AppName: "Stream.place", SubjectText: "Hello"})
	if title != "Live now" || body != "Alice is live on Stream.place\nHello" {
		t.Errorf("%q / %q", title, body)
	}
}
