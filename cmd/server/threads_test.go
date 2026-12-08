package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/spacedust"
	"github.com/grishalr/courier-social/internal/threads"
	"github.com/redis/go-redis/v9"
)

const (
	tRoot  = "at://did:plc:alice/app.bsky.feed.post/root"
	tMine  = "at://did:plc:me/app.bsky.feed.post/mine"
	tBob   = "at://did:plc:bob/app.bsky.feed.post/bob"
	tCarol = "at://did:plc:carol/app.bsky.feed.post/carol"
)

func threadRecords() map[string]map[string]interface{} {
	reply := func(text, parent string) map[string]interface{} {
		return map[string]interface{}{"text": text, "reply": map[string]interface{}{
			"root": map[string]interface{}{"uri": tRoot}, "parent": map[string]interface{}{"uri": parent}}}
	}
	return map[string]map[string]interface{}{
		tRoot:  {"text": "alice's question"},
		tMine:  reply("my answer", tRoot),
		tBob:   reply("bob to me", tMine),
		tCarol: reply("carol to bob", tBob),
	}
}

func threadSetup(t *testing.T) (*threads.Store, *redis.Client, func(ctx context.Context, uri string) (map[string]interface{}, error)) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	records := threadRecords()
	fetch := func(ctx context.Context, uri string) (map[string]interface{}, error) {
		if uri == "at://did:plc:x/app.bsky.feed.post/down" {
			return nil, fmt.Errorf("down")
		}
		return records[uri], nil
	}
	return threads.New(rdb), rdb, fetch
}

func TestThreadEndpoints(t *testing.T) {
	store, _, fetch := threadSetup(t)
	follow, silence, list, getSettings, putSettings := threadDeps{store: store, fetch: fetch}.routes()
	req := func(method, did, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/threads", strings.NewReader(body))
		if did != "" {
			r = r.WithContext(handlers.WithAuthedDID(r.Context(), did))
		}
		w := httptest.NewRecorder()
		switch {
		case method == "FOLLOW":
			follow(w, r)
		case method == "SILENCE":
			silence(w, r)
		case method == "LIST":
			list(w, r)
		case method == "GETSET":
			getSettings(w, r)
		case method == "PUTSET":
			putSettings(w, r)
		}
		return w
	}
	if w := req("FOLLOW", "", `{"uri":"`+tMine+`"}`); w.Code != 401 {
		t.Fatalf("unauthenticated: %d", w.Code)
	}
	if w := req("FOLLOW", "did:plc:me", `{"uri":"at://did:plc:a/sh.tangled.repo.issue/1"}`); w.Code != 400 {
		t.Fatalf("not a Bluesky post: %d", w.Code)
	}
	if w := req("FOLLOW", "did:plc:me", `{"uri":"at://did:plc:x/app.bsky.feed.post/down"}`); w.Code != 502 {
		t.Fatalf("unreadable: %d", w.Code)
	}
	if w := req("FOLLOW", "did:plc:me", `{"uri":"at://did:plc:x/app.bsky.feed.post/gone"}`); w.Code != 404 {
		t.Fatalf("gone: %d", w.Code)
	}
	// Following from my reply: the thread is alice's, titled with her words.
	w := req("FOLLOW", "did:plc:me", `{"uri":"`+tMine+`"}`)
	var f threads.Follow
	json.Unmarshal(w.Body.Bytes(), &f)
	if w.Code != 200 || f.Root != tRoot || len(f.Anchors) != 1 || f.Anchors[0] != tMine || f.Title != "alice's question" {
		t.Fatalf("follow: %d %s", w.Code, w.Body)
	}
	w = req("LIST", "did:plc:me", "")
	var listed struct {
		Threads []threads.Follow
		Max     int
	}
	json.Unmarshal(w.Body.Bytes(), &listed)
	if len(listed.Threads) != 1 || listed.Max != threads.Max {
		t.Fatalf("list: %s", w.Body)
	}
	// Silence from any post in it.
	if w := req("SILENCE", "did:plc:me", `{"uri":"`+tCarol+`"}`); w.Code != 200 {
		t.Fatalf("silence: %d %s", w.Code, w.Body)
	}
	if f, _ := store.Get(context.Background(), "did:plc:me", tRoot); f != nil {
		t.Fatal("still followed")
	}
	// At the cap, following by hand is refused.
	for i := 0; i < threads.Max; i++ {
		r := fmt.Sprintf("at://did:plc:z/app.bsky.feed.post/r%d", i)
		store.Follow(context.Background(), "did:plc:me", r, r, threads.Manual, "")
	}
	if w := req("FOLLOW", "did:plc:me", `{"uri":"`+tMine+`"}`); w.Code != 409 {
		t.Fatalf("at the cap: %d", w.Code)
	}
	if w := req("PUTSET", "did:plc:me", `{"followThreadsIReplyIn":true}`); w.Code != 200 {
		t.Fatalf("settings: %d", w.Code)
	}
	if w := req("GETSET", "did:plc:me", ""); !strings.Contains(w.Body.String(), `"followThreadsIReplyIn":true`) ||
		!strings.Contains(w.Body.String(), `"followThreadsIStart":false`) {
		t.Fatalf("settings: %s", w.Body)
	}
}

// A reply from the thread stream reaches the follower whose branch it's
// in, as a "thread" notification about its parent.
func TestThreadRunner(t *testing.T) {
	store, rdb, fetch := threadSetup(t)
	store.Follow(context.Background(), "did:plc:me", tRoot, tMine, threads.Manual, "")
	var mu sync.Mutex
	var got []*classifier.Notification
	var roots []string
	run := newThreadRunner(store, rdb, fetch, func(r string) bool { return r == tRoot }, func(n *classifier.Notification, root string) {
		mu.Lock()
		got = append(got, n)
		roots = append(roots, root)
		mu.Unlock()
	})
	link := func(uri string) {
		run.onLink(&spacedust.Event{Link: spacedust.Link{Operation: "create", Source: threadSource, SourceRecord: uri, Subject: tRoot}})
	}
	link(tBob)   // answers me directly: the reply notification's job
	link(tCarol) // under me
	for i := 0; i < 100; i++ {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].URI != tCarol || got[0].ForDID != "did:plc:me" || got[0].Type != classifier.Thread ||
		got[0].SubjectURI != tBob || got[0].FromDID != "did:plc:carol" || roots[0] != tRoot {
		t.Fatalf("%+v %v", got, roots)
	}
}

func TestThreadGroup(t *testing.T) {
	g := threadGroup("did:plc:me", tRoot)
	if len(g) != 32 || g == threadGroup("did:plc:you", tRoot) || g != threadGroup("did:plc:me", tRoot) {
		t.Fatal(g)
	}
}

func TestThreadPushText(t *testing.T) {
	n := &EnrichedNotification{Type: classifier.Thread, FromName: "Carol", Collection: "app.bsky.feed.post",
		SubjectText: "carol to bob", ContextText: "bob to me", ThreadRoot: tRoot}
	title, body := formatPush(n)
	if title != "In a thread you follow" || !strings.HasPrefix(body, "Carol replied in a thread you follow\ncarol to bob\n↳ bob to me") {
		t.Fatalf("%q %q", title, body)
	}
	n.Count = 3
	if _, body := formatPush(n); !strings.HasPrefix(body, "3 new replies, latest from Carol") {
		t.Fatalf("%q", body)
	}
	if pushThread(n) != tRoot {
		t.Fatal("pushes about a thread stack by its root")
	}
}

// The Jetstream backup reads every post on the network: only replies in
// followed threads go any further, decided in memory.
func TestThreadBackupFiltersInMemory(t *testing.T) {
	store, rdb, fetch := threadSetup(t)
	store.Follow(context.Background(), "did:plc:me", tRoot, tMine, threads.Manual, "")
	var mu sync.Mutex
	var got []string
	asked := 0
	run := newThreadRunner(store, rdb, fetch, func(r string) bool { mu.Lock(); asked++; mu.Unlock(); return r == tRoot },
		func(n *classifier.Notification, root string) { mu.Lock(); got = append(got, n.URI); mu.Unlock() })
	raw := func(root, parent string) json.RawMessage {
		b, _ := json.Marshal(map[string]interface{}{"text": "x", "reply": map[string]interface{}{
			"root": map[string]interface{}{"uri": root}, "parent": map[string]interface{}{"uri": parent}}})
		return b
	}
	run.onPost("at://did:plc:z/app.bsky.feed.post/top", json.RawMessage(`{"text":"not a reply"}`))
	run.onPost("at://did:plc:z/app.bsky.feed.post/elsewhere", raw("at://did:plc:q/app.bsky.feed.post/other", "at://did:plc:q/app.bsky.feed.post/other"))
	if len(run.slots) != 0 {
		t.Fatal("unfollowed posts were handed off")
	}
	run.onPost(tCarol, raw(tRoot, tBob))
	for i := 0; i < 100; i++ {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != tCarol || asked != 2 {
		t.Fatalf("got %v, asked %d", got, asked)
	}
}

func TestSilenceGonePost(t *testing.T) {
	store, _, fetch := threadSetup(t)
	_, silence, _, _, _ := threadDeps{store: store, fetch: fetch}.routes()
	r := httptest.NewRequest("POST", "/threads/silence", strings.NewReader(`{"uri":"at://did:plc:x/app.bsky.feed.post/gone"}`))
	r = r.WithContext(handlers.WithAuthedDID(r.Context(), "did:plc:me"))
	w := httptest.NewRecorder()
	silence(w, r)
	if w.Code != 404 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
