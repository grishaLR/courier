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
	// now is the stream as the repo has it; "" when deleted.
	now string
}

func newLiveRig(t *testing.T) *liveRig {
	t.Helper()
	rig := &liveRig{mr: miniredis.RunT(t), now: onAir}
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
		if strings.HasSuffix(r.URL.Path, "getRecord") {
			if rig.now == "" {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":"RecordNotFound"}`))
				return
			}
			w.Write([]byte(`{"value":` + rig.now + `}`))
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
	return r.sendAt(time.Now(), op, record)
}

func (r *liveRig) sendAt(at time.Time, op, record string) []string {
	r.told = nil
	r.w.onEvent(&jetstream.Event{Did: streamer, TimeUS: at.UnixMicro(), Commit: &jetstream.Commit{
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

	// The apps save apps someone isn't on as off: that isn't a choice
	// about streams they watch.
	r.reg.SetAppPreferences(ctx, added, map[string]bool{"place.stream": false})
	wantTold(t, "not on Stream.place", r.send("create", onAir), mutual, added)

	r.reg.RemoveLivePerson(ctx, added, streamer)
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

// A retry looks at the stream again: one that ended, or whose streamer
// turned notifications off, meanwhile isn't announced.
func TestLiveRetryLooksAgain(t *testing.T) {
	for name, now := range map[string]string{
		"ended":   `{"title":"x","endedAt":"2026-12-20T15:00:00Z"}`,
		"quieted": `{"title":"x","notificationSettings":{"pushNotification":false}}`,
		"deleted": "",
	} {
		r := newLiveRig(t)
		r.reg.SetLiveLevel(context.Background(), follower, registry.LiveFollows)
		r.now = now
		r.w.do(context.Background(), liveJob{streamer: streamer, at: time.Now(), among: []string{follower}, try: 1,
			notif: &classifier.Notification{Type: classifier.Live, FromDID: streamer, URI: "at://" + streamer + "/" + resolver.LiveCollection + "/3n1"}})
		wantTold(t, name, r.told)
	}
}

// A start replayed after an outage is announced only if it's still on.
func TestLiveReplay(t *testing.T) {
	r := newLiveRig(t)
	r.reg.AddLivePerson(context.Background(), added, streamer)
	ago := time.Now().Add(-10 * time.Minute)
	stamp := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339Nano) }

	r.now = `{"title":"x","lastSeenAt":"` + stamp(20*time.Second) + `"}`
	wantTold(t, "still on", r.sendAt(ago, "create", onAir), added)
	r.now = `{"title":"x","lastSeenAt":"` + stamp(9*time.Minute) + `"}`
	wantTold(t, "went quiet without ending", r.sendAt(ago, "create", onAir))
	r.now = `{"title":"x","endedAt":"` + stamp(time.Minute) + `"}`
	wantTold(t, "over", r.sendAt(ago, "create", onAir))
	wantTold(t, "just started: not looked up", r.send("create", onAir), added)

	// The repo can't be read: nobody is told until it can.
	old := liveRetry
	liveRetry = []time.Duration{time.Millisecond}
	defer func() { liveRetry = old }()
	r.now = onAir
	r.down.Store(true)
	wantTold(t, "can't tell", r.sendAt(ago, "create", onAir))
	r.down.Store(false)
	select {
	case j := <-r.w.queue:
		r.w.do(context.Background(), j)
	case <-time.After(5 * time.Second):
		t.Fatal("no retry")
	}
	wantTold(t, "retry", r.told, added)
}

// What's learned from a repo counts as known: the next event that differs
// corrects it.
func TestLiveLatestThenEvent(t *testing.T) {
	r := newLiveRig(t)
	ctx := context.Background()
	r.send("create", onAir) // known: on
	r.latest = `{"value":{"title":"x","notificationSettings":{"pushNotification":false}}}`
	r.w.checkLatest(ctx, streamer)
	if off, _ := r.reg.IsLivePushOff(ctx, streamer); !off {
		t.Fatal("not learned")
	}
	r.send("update", onAir)
	if off, _ := r.reg.IsLivePushOff(ctx, streamer); off {
		t.Error("not corrected")
	}
}

// Quick changes handled by several workers at once: the last one stands.
func TestLiveQuickChanges(t *testing.T) {
	r := newLiveRig(t)
	ctx := context.Background()
	const quiet = `{"title":"x","notificationSettings":{"pushNotification":false}}`
	for i := range 50 {
		for _, rec := range []string{quiet, onAir, quiet, onAir}[i%2:] {
			r.w.onEvent(&jetstream.Event{Did: streamer, Commit: &jetstream.Commit{
				Operation: "update", Collection: resolver.LiveCollection, RKey: "3n1", Record: json.RawMessage(rec)}})
		}
		var wg sync.WaitGroup
		for len(r.w.queue) > 0 {
			j := <-r.w.queue
			wg.Add(1)
			go func() { defer wg.Done(); r.w.do(ctx, j) }()
		}
		wg.Wait()
		if off, _ := r.reg.IsLivePushOff(ctx, streamer); off {
			t.Fatal("an older change stands")
		}
	}
}

// A stream's thumbnail is hidden by its streamer's account labels or their
// warnings on Stream.place, and when either can't be read.
func TestStreamLabels(t *testing.T) {
	uri := "at://" + streamer + "/" + resolver.LiveCollection + "/3n1"
	down := errors.New("down")
	warned := func(w string) map[string]interface{} {
		return map[string]interface{}{"contentWarnings": map[string]interface{}{
			"warnings": []interface{}{"place.stream.metadata.contentWarnings#" + w}}}
	}
	for _, c := range []struct {
		name         string
		adult        bool
		config       map[string]interface{}
		perr, cerr   error
		want, missed bool
	}{
		{name: "nothing said"},
		{name: "account labelled", adult: true, want: true},
		{name: "nudity", config: warned("nudity"), want: true},
		{name: "strong language", config: warned("language")},
		{name: "profile unread", perr: down, want: true, missed: true},
		{name: "warnings unread", cerr: down, want: true, missed: true},
	} {
		fetch := func(_ context.Context, u string) (map[string]interface{}, error) {
			if u == uri {
				return map[string]interface{}{"title": "x", "thumb": map[string]interface{}{
					"$type": "blob", "mimeType": "image/jpeg", "ref": map[string]interface{}{"$link": "bafy"}}}, nil
			}
			return c.config, c.cerr
		}
		labels := withStreamLabels(func(context.Context, string) ([]string, error) { return nil, nil },
			func(context.Context, string) (*ProfileCard, error) { return &ProfileCard{Sensitive: c.adult}, c.perr }, fetch)
		s := newDetails(fetch, nil, labels).Side(context.Background(), uri)
		if len(s.Media) != 1 || s.Sensitive != c.want || s.Missing != c.missed {
			t.Errorf("%s: %+v", c.name, s)
		}
	}
}
