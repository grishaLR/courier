package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/resolver"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// A fake Slingshot whose records say which one they are: the reply
// ("theirs") or the post it replied to ("yours").
func textResolver(t *testing.T) (*resolver.Resolver, *atomic.Int32) {
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "getRecord") {
			w.WriteHeader(404)
			return
		}
		fetches.Add(1)
		text := "yours"
		if r.URL.Query().Get("repo") == "did:plc:them" {
			text = "theirs"
		}
		json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{"text": text}})
	}))
	t.Cleanup(srv.Close)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	lr := resolver.New(rdb, svc.New(svc.Config{HTTP: srv.Client()}))
	lr.SlingshotURL = srv.URL
	return lr, &fetches
}

func reply(record string) *classifier.Notification {
	n := &classifier.Notification{
		Type: classifier.Reply, FromDID: "did:plc:them", ForDID: "did:plc:me",
		Collection: "app.bsky.feed.post",
		URI:        "at://did:plc:them/app.bsky.feed.post/r1",
		SubjectURI: "at://did:plc:me/app.bsky.feed.post/p1",
	}
	if record != "" {
		n.Record = json.RawMessage(record)
	}
	return n
}

func TestReplyShowsTheirTextFromTheEvent(t *testing.T) {
	lr, fetches := textResolver(t)
	e := enrichNotification(context.Background(), reply(`{"text":"great point"}`), nil, nil, lr, nil, nil)
	if e.SubjectText != "great point" || e.ContextText != "yours" {
		t.Fatalf("got %q, context %q", e.SubjectText, e.ContextText)
	}
	if fetches.Load() != 1 { // only what it replied to
		t.Fatalf("fetched %d records, want 1", fetches.Load())
	}
}

// Spacedust sends only the link: the reply itself is fetched, not the post
// it replied to.
func TestReplyFetchesTheirTextWhenNotInTheEvent(t *testing.T) {
	lr, _ := textResolver(t)
	e := enrichNotification(context.Background(), reply(""), nil, nil, lr, nil, nil)
	if e.SubjectText != "theirs" {
		t.Fatalf("got %q", e.SubjectText)
	}
	_, body := formatPush(e)
	if !strings.HasSuffix(body, "replied to you\ntheirs\n↳ yours") {
		t.Fatalf("body %q", body)
	}
}

func TestQuoteAndMentionShowTheirText(t *testing.T) {
	lr, _ := textResolver(t)
	for _, typ := range []classifier.NotificationType{classifier.Quote, classifier.Mention} {
		n := reply(`{"text":"look at this"}`)
		n.Type = typ
		want := "\nlook at this\n↳ yours" // a quote: what they quoted
		if typ == classifier.Mention {
			n.SubjectURI = "did:plc:me" // the subject is you, not a post
			want = "\nlook at this"
		}
		e := enrichNotification(context.Background(), n, nil, nil, lr, nil, nil)
		e.FromName = "Alice"
		if _, body := formatPush(e); !strings.HasSuffix(body, want) {
			t.Fatalf("%s: body %q", typ, body)
		}
	}
}

// A like still shows the post that was liked: that's yours.
func TestLikeStillShowsYourPost(t *testing.T) {
	lr, _ := textResolver(t)
	n := reply("")
	n.Type, n.Collection, n.URI = classifier.Like, "app.bsky.feed.like", "at://did:plc:them/app.bsky.feed.like/l1"
	if e := enrichNotification(context.Background(), n, nil, nil, lr, nil, nil); e.SubjectText != "yours" {
		t.Fatalf("got %q", e.SubjectText)
	}
}

// Other apps' comments show their words too, with what was commented on as
// context, and still open what was commented on.
func TestOtherAppsCommentsShowBoth(t *testing.T) {
	lr, _ := textResolver(t)
	n := reply("")
	n.Collection = "sh.tangled.repo.issue.comment"
	n.URI = "at://did:plc:them/sh.tangled.repo.issue.comment/c1"
	n.SubjectURI = "at://did:plc:me/sh.tangled.repo.issue/i1"
	e := enrichNotification(context.Background(), n, nil, nil, lr, nil, nil)
	if e.SubjectText != "theirs" || e.ContextText != "yours" {
		t.Fatalf("got %q, context %q", e.SubjectText, e.ContextText)
	}
	if strings.Contains(e.DeepLink, "issue.comment") {
		t.Fatalf("opens the comment record: %q", e.DeepLink)
	}
}

// An image-only reply came with its record: it has no text, and fetching
// it again won't change that.
func TestTextlessReplyIsNotFetchedAgain(t *testing.T) {
	lr, fetches := textResolver(t)
	e := enrichNotification(context.Background(), reply(`{"text":"","embed":{"$type":"app.bsky.embed.images"}}`), nil, nil, lr, nil, nil)
	if e.SubjectText != "" || fetches.Load() != 1 { // only the context
		t.Fatalf("text %q, %d fetches", e.SubjectText, fetches.Load())
	}
	if _, body := formatPush(e); !strings.HasSuffix(body, "replied to you\n↳ yours") {
		t.Fatalf("body %q", body)
	}
}

// Tapping a reply, quote or mention opens their post, including a
// Spacedust mention whose subject is a DID rather than a post.
func TestBlueskyPostsOpenTheirPost(t *testing.T) {
	lr, _ := textResolver(t)
	for _, tc := range []struct {
		typ     classifier.NotificationType
		subject string
	}{
		{classifier.Reply, "at://did:plc:me/app.bsky.feed.post/p1"},
		{classifier.Quote, "at://did:plc:me/app.bsky.feed.post/p1"},
		{classifier.Mention, "did:plc:me"},
	} {
		n := reply(`{"text":"hi"}`)
		n.Type, n.SubjectURI = tc.typ, tc.subject
		e := enrichNotification(context.Background(), n, nil, nil, lr, nil, nil)
		if !strings.HasSuffix(e.DeepLink, "/post/r1") {
			t.Errorf("%s: deep link %q", tc.typ, e.DeepLink)
		}
	}
	// A like still opens your post.
	n := reply("")
	n.Type, n.Collection, n.URI = classifier.Like, "app.bsky.feed.like", "at://did:plc:them/app.bsky.feed.like/l1"
	if e := enrichNotification(context.Background(), n, nil, nil, lr, nil, nil); !strings.HasSuffix(e.DeepLink, "/post/p1") {
		t.Errorf("like: deep link %q", e.DeepLink)
	}
}

// What a comment answered, missing when the push went out, is filled in
// later, and their words already shown are kept.
func TestMissingContextIsRefilled(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("repo") == "did:plc:them" {
			json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{"body": "theirs"}})
			return
		}
		if down.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{"title": "yours"}})
	}))
	defer srv.Close()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	lr := resolver.New(rdb, svc.New(svc.Config{HTTP: srv.Client(), FailuresToOpen: 1000}))
	lr.SlingshotURL = srv.URL
	// The PDS fallback asks the same fake (cached, so no PLC lookup).
	for _, did := range []string{"did:plc:me", "did:plc:them"} {
		rdb.Set(context.Background(), "pds:"+did, srv.URL, 0)
	}

	n := reply("")
	n.Collection = "sh.tangled.repo.issue.comment"
	n.URI = "at://did:plc:them/sh.tangled.repo.issue.comment/c1"
	n.SubjectURI = "at://did:plc:me/sh.tangled.repo.issue/i1"
	e := enrichNotification(context.Background(), n, nil, nil, lr, nil, nil)
	if e.SubjectText != "theirs" || e.ContextText != "" || len(e.Incomplete) != 1 || e.Incomplete[0] != missingText {
		t.Fatalf("while down: %q / %q %v", e.SubjectText, e.ContextText, e.Incomplete)
	}
	down.Store(false)
	rehydrate(context.Background(), hydrateDeps{lr: lr}, e)
	if e.SubjectText != "theirs" || e.ContextText != "yours" || len(e.Incomplete) != 0 {
		t.Fatalf("after recovery: %q / %q %v", e.SubjectText, e.ContextText, e.Incomplete)
	}
}
