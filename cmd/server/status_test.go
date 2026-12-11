package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/jetstream"
	"github.com/grishalr/courier-social/internal/resolver"
	"github.com/grishalr/courier-social/internal/svc"
)

func statusEvent(author, rkey, record string) *jetstream.Event {
	return &jetstream.Event{Did: author, Kind: "commit", Commit: &jetstream.Commit{
		Operation: "create", Collection: resolver.StatusCollection, RKey: rkey, Record: json.RawMessage(record)}}
}

// A status reaches the Courier users who follow its author, and nobody
// else; who follows whom is asked once per author, for all users at once.
func TestStatusReachesFollowers(t *testing.T) {
	const author = "did:plc:poster"
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/xrpc/app.bsky.graph.getRelationships" || r.URL.Query().Get("actor") != author {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		calls = append(calls, strings.Join(r.URL.Query()["others"], ","))
		mu.Unlock()
		var rels []map[string]string
		for _, o := range r.URL.Query()["others"] {
			rel := map[string]string{"did": o}
			if o == "did:plc:fan" || o == "did:plc:late" {
				rel["followedBy"] = "at://" + o + "/app.bsky.graph.follow/3k"
			}
			rels = append(rels, rel)
		}
		json.NewEncoder(w).Encode(map[string]any{"actor": author, "relationships": rels})
	}))
	defer srv.Close()

	var umu sync.Mutex
	users := []string{"did:plc:fan", "did:plc:stranger", author}
	got := make(chan *classifier.Notification, 10)
	w := newStatusWatcher(svc.New(svc.Config{HTTP: srv.Client()}), srv.URL,
		func(context.Context) []string { umu.Lock(); defer umu.Unlock(); return append([]string(nil), users...) },
		func(n *classifier.Notification) { got <- n })
	now := time.Date(2026, 12, 10, 22, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return now }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.run(ctx)

	w.onEvent(statusEvent(author, "3n4e7i3nufs2h", `{"emoji":"custom:bufo-vibe-dance","text":"feeling loose","createdAt":"2026-12-10T21:59:00Z"}`))
	n := <-got
	if n.ForDID != "did:plc:fan" || n.Type != classifier.Status || n.FromDID != author ||
		n.URI != "at://"+author+"/"+resolver.StatusCollection+"/3n4e7i3nufs2h" {
		t.Fatalf("got %+v", n)
	}
	select {
	case extra := <-got:
		t.Fatalf("also for %s", extra.ForDID)
	case <-time.After(100 * time.Millisecond):
	}

	// Already over: nobody hears of it.
	w.onEvent(statusEvent(author, "3n4old", `{"emoji":"🌱","expires":"2026-12-10T21:00:00Z"}`))
	// A new user: only they are asked about; the others are remembered.
	umu.Lock()
	users = append(users, "did:plc:late")
	umu.Unlock()
	w.onEvent(statusEvent(author, "3n4new", `{"emoji":"🌱","text":"repotting"}`))
	var to []string
	for range 2 {
		to = append(to, (<-got).ForDID)
	}
	sort.Strings(to)
	if strings.Join(to, " ") != "did:plc:fan did:plc:late" {
		t.Errorf("second status went to %v", to)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 || calls[0] != "did:plc:fan,did:plc:stranger" || calls[1] != "did:plc:late" {
		t.Errorf("asked %q", calls)
	}

	// Not a status, or not new: ignored.
	w.onEvent(&jetstream.Event{Did: author, Kind: "commit", Commit: &jetstream.Commit{Operation: "delete", Collection: resolver.StatusCollection, RKey: "3n4new"}})
	select {
	case extra := <-got:
		t.Fatalf("a delete notified %s", extra.ForDID)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestFormatPushCommentAndStatus(t *testing.T) {
	for _, tc := range []struct {
		n           EnrichedNotification
		title, body string
	}{
		{EnrichedNotification{Type: classifier.Comment, FromName: "Ana", AppName: "pckt", SubjectURI: "at://did:plc:me/site.standard.document/3m",
			SubjectText: "check out the Clicks Communicator", ContextText: "Phones with keyboards"},
			"New Comment from pckt", "Ana commented on your post\ncheck out the Clicks Communicator\n↳ Phones with keyboards"},
		{EnrichedNotification{Type: classifier.Status, FromName: "Ana", AppName: "status", SubjectText: "🌱 repotting"},
			"Ana’s status", "🌱 repotting"},
		{EnrichedNotification{Type: classifier.Status, FromHandle: "ana.test", AppName: "status"},
			"New Status from status", "ana.test posted a status"},
	} {
		title, body := formatPush(&tc.n)
		if title != tc.title || body != tc.body {
			t.Errorf("%s: %q / %q", tc.n.Type, title, body)
		}
	}
}

// A status's expanded view: its line, and a custom emoji as its picture.
func TestStatusSide(t *testing.T) {
	s := statusSide("at://x/"+resolver.StatusCollection+"/1", map[string]interface{}{"emoji": "custom:bufo-vibe-dance", "text": "feeling loose"})
	if s.Text != "feeling loose" || len(s.Media) != 1 || s.Media[0].Full != "https://find-bufo.com/e/bufo-vibe-dance.png" || s.Media[0].Alt != "bufo vibe dance" {
		t.Errorf("custom: %+v", s)
	}
	s = statusSide("at://x/"+resolver.StatusCollection+"/2", map[string]interface{}{"emoji": "🌱", "text": "repotting"})
	if s.Text != "🌱 repotting" || len(s.Media) != 0 {
		t.Errorf("plain: %+v", s)
	}
}

// A pack's emoji is named for itself, not its pack.
func TestStatusSidePackEmojiAlt(t *testing.T) {
	s := statusSide("at://x/"+resolver.StatusCollection+"/1", map[string]interface{}{"emoji": "custom:pack/bufo-wave"})
	if len(s.Media) != 1 || s.Media[0].Alt != "bufo wave" {
		t.Fatalf("%+v", s.Media)
	}
}

// A Leaflet reply holds no words: its expanded view is the reply post it
// names.
func TestLeafletReplyShowsTheReplyPost(t *testing.T) {
	reply := "at://did:plc:them/pub.leaflet.interactions.reply/3mr"
	post := "at://did:plc:them/pub.leaflet.document/3mreply"
	records := map[string]map[string]interface{}{
		reply: {"subject": "at://did:plc:me/pub.leaflet.document/3ma", "document": post},
		post: {"title": "Re: thread viewer", "pages": []interface{}{map[string]interface{}{"blocks": []interface{}{
			map[string]interface{}{"block": map[string]interface{}{"plaintext": "Love this."}}}}}},
	}
	d := detailsDeps{details: newDetails(func(_ context.Context, uri string) (map[string]interface{}, error) {
		return records[uri], nil
	}, nil, nil)}
	s := d.theirSide(context.Background(), &EnrichedNotification{Collection: "pub.leaflet.interactions.reply", URI: reply})
	if s.URI != post || s.Text != "Re: thread viewer\n\nLove this." {
		t.Errorf("got %+v", s)
	}
}

// A status's custom emoji is its picture, in the push and the inbox.
func TestStatusImage(t *testing.T) {
	for emoji, want := range map[string]string{
		"custom:bufo-vibe-dance": "https://find-bufo.com/e/bufo-vibe-dance.png",
		"🌱":                      "",
	} {
		e := enrichNotification(context.Background(), &classifier.Notification{
			Type: classifier.Status, FromDID: "did:plc:poster", ForDID: "did:plc:fan",
			Collection: resolver.StatusCollection, URI: "at://did:plc:poster/" + resolver.StatusCollection + "/3n",
			Record: json.RawMessage(`{"emoji":"` + emoji + `","text":"hi"}`),
		}, nil, nil, nil, nil, nil)
		if e.Image != want {
			t.Errorf("%s: image %q", emoji, e.Image)
		}
	}
}

// Workers share the follower cache: many statuses from one author while
// users arrive must not write one map at once (run with -race). A failed
// lookup still delivers to the followers found before it.
func TestStatusWatcherConcurrentAndPartial(t *testing.T) {
	const author = "did:plc:author"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		others := r.URL.Query()["others"]
		if slices.Contains(others, "did:plc:broken") {
			w.WriteHeader(400)
			return
		}
		var rels []map[string]string
		for _, o := range others {
			rels = append(rels, map[string]string{"did": o, "followedBy": "at://" + o + "/app.bsky.graph.follow/3k"})
		}
		json.NewEncoder(w).Encode(map[string]any{"actor": author, "relationships": rels})
	}))
	defer srv.Close()

	var umu sync.Mutex
	var users []string
	for i := range statusOthers {
		users = append(users, fmt.Sprintf("did:plc:u%02d", i))
	}
	got := make(chan *classifier.Notification, 1000)
	w := newStatusWatcher(svc.New(svc.Config{HTTP: srv.Client()}), srv.URL,
		func(context.Context) []string { umu.Lock(); defer umu.Unlock(); return append([]string(nil), users...) },
		func(n *classifier.Notification) { got <- n })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.run(ctx)
	for i := range 20 {
		umu.Lock()
		users = append(users, fmt.Sprintf("did:plc:late%02d", i))
		umu.Unlock()
		w.onEvent(statusEvent(author, fmt.Sprintf("3n%02d", i), `{"emoji":"🌱"}`))
	}
	deadline := time.After(5 * time.Second)
	for seen := 0; seen < 20*statusOthers; {
		select {
		case <-got:
			seen++
		case <-deadline:
			t.Fatalf("only %d delivered", seen)
		}
	}

	// A second batch that fails: the first batch's followers still hear.
	umu.Lock()
	users = users[:statusOthers]
	users = append(users, "did:plc:broken")
	umu.Unlock()
	w.mu.Lock()
	w.cache = map[string]statusFollowers{}
	w.mu.Unlock()
	for len(got) > 0 {
		<-got
	}
	w.onEvent(statusEvent(author, "3nbroken", `{"emoji":"🌱"}`))
	for range statusOthers {
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("first batch's followers not told")
		}
	}
}
