package catchup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/spacedust"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

func tid(t time.Time) string {
	const chars = "234567abcdefghijklmnopqrstuvwxyz"
	v := uint64(t.UnixMicro()) << 10
	b := make([]byte, 13)
	for i := 12; i >= 0; i-- {
		b[i] = chars[v&31]
		v >>= 5
	}
	return string(b)
}

func TestClockRecordsAStretchNobodyCovered(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	c := NewClock(rdb)
	c.Now = func() time.Time { return now }
	ctx := context.Background()

	if _, ok := c.Covered(ctx); ok {
		t.Fatal("window on the first tick")
	}
	now = now.Add(30 * time.Second)
	if _, ok := c.Covered(ctx); ok {
		t.Fatal("window after a normal tick")
	}
	// A routine recovery (a reconnect's gap replay, or the standby taking
	// over) leaves the clock a few minutes behind: not a window.
	now = now.Add(3*time.Minute + 15*time.Second)
	if _, ok := c.Covered(ctx); ok {
		t.Fatal("window after a routine recovery")
	}
	covered := now
	now = now.Add(10 * time.Minute) // nobody ticked
	w, ok := c.Covered(ctx)
	if !ok || !w.From.Equal(covered) || !w.To.Equal(now) {
		t.Fatalf("got %v %v; want %s → %s", w, ok, covered, now)
	}
	// Another machine ticking just after sees no new window.
	if _, ok := c.Covered(ctx); ok {
		t.Fatal("same window recorded twice")
	}
	if ws := Windows(ctx, rdb, now); len(ws) != 1 || ws[0].ID() != w.ID() {
		t.Fatalf("windows %v", ws)
	}
	// Windows older than Keep aren't offered.
	if ws := Windows(ctx, rdb, now.Add(Keep+time.Hour)); len(ws) != 0 {
		t.Fatalf("old windows %v", ws)
	}
}

const me = "did:plc:me"

// fakeConstellation: a follow and a mention of me, a like on my post, and
// links that aren't notifications; records in and out of the window.
func fakeConstellation(t *testing.T, w Window, down *atomic.Bool) *httptest.Server {
	in := tid(w.From.Add(time.Minute))
	in2 := tid(w.From.Add(2 * time.Minute))
	before := tid(w.From.Add(-time.Hour))
	after := tid(w.To.Add(time.Hour))
	post := "at://" + me + "/app.bsky.feed.post/p1"
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(rw, "down", http.StatusBadGateway)
			return
		}
		q := r.URL.Query()
		enc := json.NewEncoder(rw)
		switch r.URL.Path {
		case "/links/all":
			switch q.Get("target") {
			case me:
				enc.Encode(map[string]any{"links": map[string]any{
					"app.bsky.graph.follow": map[string]any{".subject": map[string]int{"records": 9}},
					"app.bsky.feed.post": map[string]any{
						".facets[].features[app.bsky.richtext.facet#mention].did": map[string]int{"records": 1},
					},
					"app.bsky.graph.block": map[string]any{".subject": map[string]int{"records": 1}}, // not a notification
				}})
			case post:
				enc.Encode(map[string]any{"links": map[string]any{
					"app.bsky.feed.like": map[string]any{".subject.uri": map[string]int{"records": 3}},
					"app.bsky.feed.post": map[string]any{".reply.root.uri": map[string]int{"records": 1}}, // not to me
				}})
			case "at://" + me + "/app.bsky.feed.post/huge":
				http.Error(rw, "timeout", http.StatusGatewayTimeout)
			default:
				enc.Encode(map[string]any{"links": map[string]any{}})
			}
		case "/xrpc/blue.microcosm.links.getBacklinks":
			rec := func(did, col, rkey string) map[string]string {
				return map[string]string{"did": did, "collection": col, "rkey": rkey}
			}
			var recs []map[string]string
			switch q.Get("source") {
			case "app.bsky.graph.follow:subject":
				// Newest first; the second page is wholly older.
				if q.Get("cursor") == "" {
					recs = []map[string]string{rec("did:plc:late", "app.bsky.graph.follow", after), rec("did:plc:fan", "app.bsky.graph.follow", in2)}
					enc.Encode(map[string]any{"records": recs, "cursor": "next"})
					return
				}
				recs = []map[string]string{rec("did:plc:old", "app.bsky.graph.follow", before)}
			case "app.bsky.feed.post:facets[].features[app.bsky.richtext.facet#mention].did":
				recs = []map[string]string{rec("did:plc:pal", "app.bsky.feed.post", in)}
			case "app.bsky.feed.like:subject.uri":
				recs = []map[string]string{rec("did:plc:fan", "app.bsky.feed.like", in), rec(me, "app.bsky.feed.like", in2)}
			default:
				t.Errorf("asked for %s", q.Get("source"))
			}
			enc.Encode(map[string]any{"records": recs, "cursor": nil})
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestBackfillFindsWhatPointedAtTheUserDuringTheWindow(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	w := Window{From: time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Millisecond), To: time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Millisecond)}
	var down atomic.Bool
	srv := fakeConstellation(t, w, &down)
	b := NewBackfiller(rdb, svc.New(svc.Config{HTTP: srv.Client(), FailuresToOpen: 1000}), srv.URL)
	b.Sources = map[string]bool{
		"app.bsky.graph.follow:subject": true, "app.bsky.feed.post:facets.features.did": true,
		"app.bsky.feed.like:subject.uri": true, "app.bsky.feed.post:reply.parent.uri": true,
	}
	b.Targets = func(context.Context, string, Window) []string {
		return []string{me, "at://" + me + "/app.bsky.feed.post/p1"}
	}
	var got []*classifier.Notification
	b.Deliver = func(_ context.Context, did string, l Link) bool {
		n := spacedust.ClassifyLink(&spacedust.Event{Link: spacedust.Link{Source: l.Source, SourceRecord: l.Record, Subject: l.Target}})
		got = append(got, n)
		return true
	}
	ctx := context.Background()

	down.Store(true)
	if _, err := b.User(ctx, me, w); err == nil {
		t.Fatal("no error with Constellation down")
	}
	if _, done := Found(ctx, rdb, w, me); done {
		t.Fatal("a failed run counted as done")
	}

	down.Store(false)
	n, err := b.User(ctx, me, w)
	if err != nil || n != 3 {
		t.Fatalf("stored %d, %v; want 3", n, err)
	}
	types := map[classifier.NotificationType]string{}
	for _, g := range got {
		types[g.Type] = g.FromDID
	}
	if types[classifier.Follow] != "did:plc:fan" || types[classifier.Mention] != "did:plc:pal" || types[classifier.Like] != "did:plc:fan" || len(got) != 3 {
		t.Fatalf("got %+v", types)
	}
	if found, done := Found(ctx, rdb, w, me); !done || found != 3 {
		t.Fatalf("result %d %v", found, done)
	}
}

func TestPaths(t *testing.T) {
	if got := spacedustPath(".facets[].features[app.bsky.richtext.facet#mention].did"); got != "facets.features.did" {
		t.Errorf("mention: %q", got)
	}
	if got := spacedustPath(".subject.uri"); got != "subject.uri" {
		t.Errorf("like: %q", got)
	}
	b := &Backfiller{Sources: map[string]bool{"social.grain.favorite:subject.uri": true, "x.y:subject": true}}
	for src, want := range map[string]bool{
		"social.grain.favorite:subject":     true, // the record has a bare URI
		"social.grain.favorite:subject.uri": true,
		"x.y:subject.uri":                   true,
		"app.bsky.feed.post:reply.root.uri": false,
	} {
		if b.wanted(src) != want {
			t.Errorf("%s: want %v", src, want)
		}
	}
}

func TestUserKeepsTheNewestAndSkipsAFailedTarget(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	w := Window{From: time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Millisecond), To: time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Millisecond)}
	var down atomic.Bool
	srv := fakeConstellation(t, w, &down)
	b := NewBackfiller(rdb, svc.New(svc.Config{HTTP: srv.Client(), FailuresToOpen: 1000}), srv.URL)
	b.Sources = map[string]bool{"app.bsky.graph.follow:subject": true, "app.bsky.feed.post:facets.features.did": true, "app.bsky.feed.like:subject.uri": true}
	// A third target that fails (another host, unreachable).
	b.Targets = func(context.Context, string, Window) []string {
		return []string{me, "at://" + me + "/app.bsky.feed.post/p1", "at://" + me + "/app.bsky.feed.post/huge"}
	}
	b.MaxStore = 2
	var order []time.Time
	b.Deliver = func(_ context.Context, did string, l Link) bool { order = append(order, l.Made); return true }
	n, err := b.User(context.Background(), me, w)
	if err != nil || n != 2 {
		t.Fatalf("stored %d, %v; want the newest 2", n, err)
	}
	// Of three found (minutes 1, 1 and 2), the newest two, oldest first,
	// so the newest lands on top of the inbox.
	if !order[0].Before(order[1]) || !order[1].Equal(w.From.Add(2*time.Minute).Truncate(time.Millisecond)) {
		t.Fatalf("order %v", order)
	}
}

// A run that runs out of time isn't recorded as done.
func TestCutShortRunIsRetried(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	w := Window{From: time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Millisecond), To: time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Millisecond)}
	var down atomic.Bool
	srv := fakeConstellation(t, w, &down)
	b := NewBackfiller(rdb, svc.New(svc.Config{HTTP: srv.Client(), FailuresToOpen: 1000}), srv.URL)
	b.Sources = map[string]bool{"app.bsky.graph.follow:subject": true}
	ctx, cancel := context.WithCancel(context.Background())
	b.Targets = func(context.Context, string, Window) []string {
		cancel() // time runs out after listing targets
		return []string{me, "at://" + me + "/app.bsky.feed.post/p1"}
	}
	b.Deliver = func(context.Context, string, Link) bool { return true }
	if _, err := b.User(ctx, me, w); err == nil {
		t.Fatal("no error for a run cut short")
	}
	if _, done := Found(context.Background(), rdb, w, me); done {
		t.Fatal("a cut-short run recorded as done")
	}
}

// Targets are records from before the window ended, paging back past newer
// ones; keys that aren't TIDs are kept.
func TestRepoTargetsComeFromBeforeTheWindow(t *testing.T) {
	w := Window{From: time.Now().Add(-50 * time.Hour), To: time.Now().Add(-48 * time.Hour)}
	newer := func(i int) string { return tid(time.Now().Add(-time.Duration(i) * time.Minute)) }
	older := func(i int) string { return tid(w.To.Add(-time.Duration(i) * time.Minute)) }
	pds := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		enc := json.NewEncoder(rw)
		switch {
		case r.URL.Path == "/xrpc/com.atproto.repo.describeRepo":
			enc.Encode(map[string]any{"collections": []string{"app.bsky.feed.post", "social.grain.gallery", "com.other.thing"}})
		case q.Get("collection") == "app.bsky.feed.post" && q.Get("cursor") == "":
			var recs []map[string]string
			for i := 1; i <= 100; i++ { // all written after the window
				recs = append(recs, map[string]string{"uri": "at://" + me + "/app.bsky.feed.post/" + newer(i)})
			}
			enc.Encode(map[string]any{"records": recs, "cursor": "p2"})
		case q.Get("collection") == "app.bsky.feed.post":
			enc.Encode(map[string]any{"records": []map[string]string{
				{"uri": "at://" + me + "/app.bsky.feed.post/" + older(1)},
				{"uri": "at://" + me + "/app.bsky.feed.post/" + older(2)},
			}})
		case q.Get("collection") == "social.grain.gallery":
			enc.Encode(map[string]any{"records": []map[string]string{
				{"uri": "at://" + me + "/social.grain.gallery/" + newer(1)},
				{"uri": "at://" + me + "/social.grain.gallery/self"},
			}})
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	}))
	defer pds.Close()
	targets := RepoTargets(svc.New(svc.Config{HTTP: pds.Client()}), func(context.Context, string) string { return pds.URL },
		[]string{"app.bsky", "social.grain"})(context.Background(), me, w)
	want := []string{me, "at://" + me + "/app.bsky.feed.post/" + older(1), "at://" + me + "/app.bsky.feed.post/" + older(2), "at://" + me + "/social.grain.gallery/self"}
	if len(targets) != len(want) {
		t.Fatalf("got %v", targets)
	}
	for i := range want {
		if targets[i] != want[i] {
			t.Fatalf("got %v, want %v", targets, want)
		}
	}
}
