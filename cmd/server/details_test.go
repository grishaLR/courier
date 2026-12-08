package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/media"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// A reply with a photo, to a post with a photo: "see more" shows both,
// only to the person it notified; a failed fetch is retried, a good one
// cached.
func TestDetailsEndpoint(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	const reply = "at://did:plc:them/app.bsky.feed.post/r1"
	const post = "at://did:plc:me/app.bsky.feed.post/p1"
	photo := func(cid string) string {
		return `{"embed":{"images":[{"alt":"` + cid + `","image":{"$type":"blob","ref":{"$link":"` + cid + `"},"mimeType":"image/jpeg"}}]}}`
	}
	records := map[string]string{
		reply: `{"text":"ha, love it",` + photo("theirs")[1:],
		post:  `{"text":"\n\nmy cat\nsleeping",` + photo("mine")[1:],
	}
	var down atomic.Bool
	var fetches atomic.Int32
	d := detailsDeps{reg: reg, rdb: rdb, details: &media.Details{
		Fetch: func(ctx context.Context, uri string) (map[string]interface{}, error) {
			fetches.Add(1)
			if down.Load() && uri == post {
				return nil, errors.New("down")
			}
			var m map[string]interface{}
			json.Unmarshal([]byte(records[uri]), &m)
			return m, nil
		},
	}}
	storeNotification(reg, "did:plc:me", &EnrichedNotification{
		Type: "reply", FromDID: "did:plc:them", ForDID: "did:plc:me",
		Collection: "app.bsky.feed.post", URI: reply, SubjectURI: post, CreatedAt: "2026-12-08T00:00:00Z",
	})
	h := detailsHandler(d)
	call := func(did, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/notifications/details", strings.NewReader(body))
		if did != "" {
			r = r.WithContext(handlers.WithAuthedDID(r.Context(), did))
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	if w := call("", `{"uri":"`+reply+`"}`); w.Code != 401 {
		t.Fatalf("unauthenticated: %d", w.Code)
	}
	if w := call("did:plc:other", `{"uri":"`+reply+`"}`); w.Code != 404 {
		t.Fatalf("someone else's: %d", w.Code)
	}

	down.Store(true)
	w := call("did:plc:me", `{"uri":"`+reply+`"}`)
	var got NotificationDetails
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != 200 || got.Theirs == nil || got.Theirs.Text != "ha, love it" || got.Subject == nil || !got.Subject.Missing {
		t.Fatalf("while down: %d %s", w.Code, w.Body)
	}

	down.Store(false)
	w = call("did:plc:me", `{"uri":"`+reply+`"}`)
	got = NotificationDetails{}
	json.Unmarshal(w.Body.Bytes(), &got)
	if got.Subject == nil || got.Subject.Missing || got.Subject.Text != "my cat\nsleeping" ||
		len(got.Subject.Media) != 1 || got.Subject.Media[0].Alt != "mine" || len(got.Theirs.Media) != 1 {
		t.Fatalf("after: %s", w.Body)
	}
	before := fetches.Load()
	call("did:plc:me", `{"uri":"`+reply+`"}`)
	if fetches.Load() != before {
		t.Fatal("fetched again: not cached")
	}
}

// One reply notifies Alice (about her post) and Bob (mentioned): each
// sees their own subject, whoever taps first.
func TestDetailsCachePerSubject(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	const reply = "at://did:plc:carol/app.bsky.feed.post/r"
	const post = "at://did:plc:alice/app.bsky.feed.post/p"
	d := detailsDeps{reg: reg, rdb: rdb, details: &media.Details{
		Fetch: func(ctx context.Context, uri string) (map[string]interface{}, error) {
			return map[string]interface{}{"text": map[string]string{reply: "hi both", post: "alice's post"}[uri]}, nil
		},
	}}
	storeNotification(reg, "did:plc:bob", &EnrichedNotification{
		Type: "mention", FromDID: "did:plc:carol", ForDID: "did:plc:bob", Collection: "app.bsky.feed.post",
		URI: reply, SubjectURI: "did:plc:bob", CreatedAt: "2026-12-08T00:00:00Z",
	})
	storeNotification(reg, "did:plc:alice", &EnrichedNotification{
		Type: "reply", FromDID: "did:plc:carol", ForDID: "did:plc:alice", Collection: "app.bsky.feed.post",
		URI: reply, SubjectURI: post, CreatedAt: "2026-12-08T00:00:00Z",
	})
	h := detailsHandler(d)
	call := func(did string) NotificationDetails {
		r := httptest.NewRequest("POST", "/notifications/details", strings.NewReader(`{"uri":"`+reply+`"}`))
		r = r.WithContext(handlers.WithAuthedDID(r.Context(), did))
		w := httptest.NewRecorder()
		h(w, r)
		var got NotificationDetails
		json.Unmarshal(w.Body.Bytes(), &got)
		return got
	}
	if got := call("did:plc:bob"); got.Subject != nil {
		t.Fatalf("bob: %+v", got.Subject)
	}
	if got := call("did:plc:alice"); got.Subject == nil || got.Subject.Text != "alice's post" {
		t.Fatalf("alice after bob: %+v", got.Subject)
	}
	if got := call("did:plc:bob"); got.Subject != nil {
		t.Fatalf("bob after alice: %+v", got.Subject)
	}
}

// The AppView's labels on a post and on its author's account both count;
// records that aren't Bluesky posts aren't asked about.
func TestAppViewLabels(t *testing.T) {
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.Write([]byte(`{"posts":[{"labels":[{"val":"bot"}],"author":{"labels":[{"val":"porn"}]}}]}`))
	}))
	defer srv.Close()
	labels := appViewLabels(svc.New(svc.Config{HTTP: srv.Client()}), srv.URL)
	got, err := labels(context.Background(), "at://did:plc:x/app.bsky.feed.post/1")
	if err != nil || !media.Warns(got) || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if got, _ := labels(context.Background(), "at://did:plc:x/social.grain.gallery/1"); got != nil || asked != 1 {
		t.Fatalf("asked about another app's record: %v, %d", got, asked)
	}
}
