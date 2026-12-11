package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

	users := []string{"did:plc:fan", "did:plc:stranger", author}
	got := make(chan *classifier.Notification, 10)
	w := newStatusWatcher(svc.New(svc.Config{HTTP: srv.Client()}), srv.URL,
		func() []string { return users }, func(n *classifier.Notification) { got <- n })
	now := time.Date(2026, 12, 10, 22, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return now }
	ctx := context.Background()

	w.onEvent(ctx, statusEvent(author, "3n4e7i3nufs2h", `{"emoji":"custom:bufo-vibe-dance","text":"feeling loose","createdAt":"2026-12-10T21:59:00Z"}`))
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
	w.onEvent(ctx, statusEvent(author, "3n4old", `{"emoji":"🌱","expires":"2026-12-10T21:00:00Z"}`))
	// A new user: only they are asked about; the others are remembered.
	users = append(users, "did:plc:late")
	w.onEvent(ctx, statusEvent(author, "3n4new", `{"emoji":"🌱","text":"repotting"}`))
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
	w.onEvent(ctx, &jetstream.Event{Did: author, Kind: "commit", Commit: &jetstream.Commit{Operation: "delete", Collection: resolver.StatusCollection, RKey: "3n4new"}})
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
