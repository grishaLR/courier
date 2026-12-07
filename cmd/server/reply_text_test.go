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
	if e.SubjectText != "great point" {
		t.Fatalf("got %q", e.SubjectText)
	}
	if fetches.Load() != 0 {
		t.Fatalf("fetched %d records, want none", fetches.Load())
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
	if !strings.HasSuffix(body, "replied to you\ntheirs") {
		t.Fatalf("body %q", body)
	}
}

func TestQuoteAndMentionShowTheirText(t *testing.T) {
	lr, _ := textResolver(t)
	for _, typ := range []classifier.NotificationType{classifier.Quote, classifier.Mention} {
		n := reply(`{"text":"look at this"}`)
		n.Type = typ
		e := enrichNotification(context.Background(), n, nil, nil, lr, nil, nil)
		e.FromName = "Alice"
		if _, body := formatPush(e); !strings.HasSuffix(body, "\nlook at this") {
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

// Other apps' comments keep showing what was commented on.
func TestTangledCommentKeepsTheSubjectPreview(t *testing.T) {
	lr, _ := textResolver(t)
	n := reply("")
	n.Collection = "sh.tangled.repo.issue.comment"
	n.URI = "at://did:plc:them/sh.tangled.repo.issue.comment/c1"
	n.SubjectURI = "at://did:plc:me/sh.tangled.repo.issue/i1"
	if e := enrichNotification(context.Background(), n, nil, nil, lr, nil, nil); e.SubjectText != "yours" {
		t.Fatalf("got %q", e.SubjectText)
	}
}

// An image-only reply came with its record: it has no text, and fetching
// it again won't change that.
func TestTextlessReplyIsNotFetchedAgain(t *testing.T) {
	lr, fetches := textResolver(t)
	e := enrichNotification(context.Background(), reply(`{"text":"","embed":{"$type":"app.bsky.embed.images"}}`), nil, nil, lr, nil, nil)
	if e.SubjectText != "" || fetches.Load() != 0 {
		t.Fatalf("text %q, %d fetches", e.SubjectText, fetches.Load())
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
