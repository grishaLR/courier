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
	"github.com/grishalr/courier-social/internal/detailslink"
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

// The phone's extensions fetch details with the push's signed link: only
// that notification, only while the link lasts; expanding marks the device
// active, a fetch when the push arrives doesn't.
func TestDetailsLink(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	ctx := context.Background()
	links, err := detailslink.Load(ctx, rdb)
	if err != nil {
		t.Fatal(err)
	}
	const reply = "at://did:plc:them/app.bsky.feed.post/r1"
	d := detailsDeps{reg: reg, rdb: rdb, links: links, details: &media.Details{
		Fetch: func(ctx context.Context, uri string) (map[string]interface{}, error) {
			return map[string]interface{}{"text": "ha"}, nil
		},
	}}
	storeNotification(reg, "did:plc:me", &EnrichedNotification{
		Type: "reply", FromDID: "did:plc:them", ForDID: "did:plc:me",
		Collection: "app.bsky.feed.post", URI: reply, CreatedAt: "2026-12-08T00:00:00Z",
	})
	if err := reg.PutDevice(ctx, "did:plc:me", registry.Device{ID: "phone", Token: "tok", Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	h := detailsLinkHandler(d)
	call := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest("POST", "/notifications/details/link", strings.NewReader(body)))
		return w
	}
	active := func() int64 {
		devs, _ := reg.Devices(ctx, "did:plc:me")
		return devs[0].ActiveAt
	}
	tok := links.Sign("did:plc:me", reply, "phone")

	w := call(`{"t":"` + tok + `"}`)
	var got NotificationDetails
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != 200 || got.Theirs == nil || got.Theirs.Text != "ha" {
		t.Fatalf("by link: %d %s", w.Code, w.Body)
	}
	if active() != 0 {
		t.Fatal("a fetch on arrival marked the device active")
	}
	if w := call(`{"t":"` + tok + `","expanded":true}`); w.Code != 200 || active() == 0 {
		t.Fatalf("expanded: %d, active %d", w.Code, active())
	}

	if w := call(`{"t":"` + tok + `x"}`); w.Code != 403 {
		t.Fatalf("tampered: %d", w.Code)
	}
	if w := call(`{}`); w.Code != 400 {
		t.Fatalf("no token: %d", w.Code)
	}
	// Signed out (or swept): its links stop working.
	reg.RemoveDevice(ctx, "did:plc:me", "phone")
	if w := call(`{"t":"` + tok + `"}`); w.Code != 403 {
		t.Fatalf("device gone: %d", w.Code)
	}
	reg.PutDevice(ctx, "did:plc:me", registry.Device{ID: "phone", Token: "tok", Platform: "ios"})
	// A valid link to something not in that inbox.
	if w := call(`{"t":"` + links.Sign("did:plc:me", "at://did:plc:x/app.bsky.feed.post/nope", "phone") + `"}`); w.Code != 404 {
		t.Fatalf("not in the inbox: %d", w.Code)
	}
}

// A follow's expanded view is who followed: the profile service's card,
// cached; without it, what the notification knows.
func TestFollowProfileCard(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	const follow = "at://did:plc:them/app.bsky.graph.follow/f1"
	storeNotification(reg, "did:plc:me", &EnrichedNotification{
		Type: "follow", FromDID: "did:plc:them", ForDID: "did:plc:me", FromName: "Them", FromHandle: "them.test", FromAvatar: "https://a/x.jpg",
		Collection: "app.bsky.graph.follow", URI: follow, CreatedAt: "2026-12-08T00:00:00Z",
	})
	call := func(d detailsDeps) NotificationDetails {
		r := httptest.NewRequest("POST", "/notifications/details", strings.NewReader(`{"uri":"`+follow+`"}`))
		r = r.WithContext(handlers.WithAuthedDID(r.Context(), "did:plc:me"))
		w := httptest.NewRecorder()
		detailsHandler(d)(w, r)
		var got NotificationDetails
		json.Unmarshal(w.Body.Bytes(), &got)
		return got
	}
	failing := detailsDeps{reg: reg, rdb: rdb, details: &media.Details{}, profile: func(context.Context, string) (*ProfileCard, error) {
		return nil, errors.New("down")
	}}
	if got := call(failing); got.Profile == nil || got.Profile.DisplayName != "Them" || got.Profile.Description != "" || got.Profile.Avatar != "" || got.Theirs != nil {
		t.Fatalf("fallback: %+v", got.Profile)
	}
	asked := 0
	working := failing
	working.profile = func(_ context.Context, did string) (*ProfileCard, error) {
		asked++
		return &ProfileCard{DID: did, DisplayName: "Them", Description: "hello, I make things"}, nil
	}
	if got := call(working); got.Profile == nil || got.Profile.Description != "hello, I make things" {
		t.Fatalf("card: %+v", got.Profile)
	}
	call(working)
	if asked != 1 {
		t.Fatalf("asked %d times: not cached", asked)
	}
}

func TestAppViewProfile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("actor") != "did:plc:them" {
			w.WriteHeader(400)
			return
		}
		w.Write([]byte(`{"did":"did:plc:them","handle":"handle.invalid","displayName":"Them","description":"bio","avatar":"https://a/x.jpg","labels":[{"val":"porn"}]}`))
	}))
	defer srv.Close()
	p, err := appViewProfile(svc.New(svc.Config{HTTP: srv.Client()}), srv.URL)(context.Background(), "did:plc:them")
	if err != nil {
		t.Fatal(err)
	}
	if p.Handle != "" || p.DisplayName != "Them" || p.Description != "bio" || !p.Sensitive {
		t.Fatalf("%+v", p)
	}
}

// Links are limited per device, not per IP.
func TestDetailsLinkPerDeviceLimit(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	ctx := context.Background()
	links, _ := detailslink.Load(ctx, rdb)
	d := detailsDeps{reg: reg, rdb: rdb, links: links, details: &media.Details{
		Fetch: func(context.Context, string) (map[string]interface{}, error) {
			return map[string]interface{}{"text": "x"}, nil
		},
	}}
	storeNotification(reg, "did:plc:me", &EnrichedNotification{Type: "reply", FromDID: "did:plc:them", ForDID: "did:plc:me", URI: "at://did:plc:them/app.bsky.feed.post/1", CreatedAt: "2026-12-08T00:00:00Z"})
	reg.PutDevice(ctx, "did:plc:me", registry.Device{ID: "a", Token: "ta", Platform: "ios"})
	reg.PutDevice(ctx, "did:plc:me", registry.Device{ID: "b", Token: "tb", Platform: "ios"})
	h := detailsLinkHandler(d)
	call := func(dev string) int {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest("POST", "/notifications/details/link", strings.NewReader(`{"t":"`+links.Sign("did:plc:me", "at://did:plc:them/app.bsky.feed.post/1", dev)+`"}`)))
		return w.Code
	}
	for i := 0; i < detailsLinkPerDevice; i++ {
		if c := call("a"); c != 200 {
			t.Fatalf("call %d: %d", i, c)
		}
	}
	if c := call("a"); c != 429 {
		t.Fatalf("over the limit: %d", c)
	}
	if c := call("b"); c != 200 {
		t.Fatalf("another device: %d", c)
	}
}
