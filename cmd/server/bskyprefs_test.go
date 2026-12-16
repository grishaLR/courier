package main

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
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

func TestBlueskyKind(t *testing.T) {
	const post = "at://did:plc:me/app.bsky.feed.post/1"
	const repost = "at://did:plc:me/app.bsky.feed.repost/1"
	for _, c := range []struct {
		collection, subject string
		t                   classifier.NotificationType
		want                string
	}{
		{"app.bsky.feed.like", post, classifier.Like, "like"},
		{"app.bsky.feed.like", repost, classifier.Like, "likeViaRepost"},
		{"app.bsky.feed.repost", post, classifier.Repost, "repost"},
		{"app.bsky.feed.repost", repost, classifier.Repost, "repostViaRepost"},
		{"app.bsky.graph.follow", "", classifier.Follow, "follow"},
		{"app.bsky.feed.post", post, classifier.Reply, "reply"},
		{"app.bsky.feed.post", "", classifier.Mention, "mention"},
		{"app.bsky.feed.post", post, classifier.Quote, "quote"},
		{"app.bsky.feed.post", post, classifier.Thread, ""},      // a thread you follow: that's the choice
		{"social.grain.favorite", post, classifier.Favorite, ""}, // not Bluesky
	} {
		if got := blueskyKind(c.collection, c.subject, c.t); got != c.want {
			t.Errorf("%s %s %s: got %q, want %q", c.collection, c.subject, c.t, got, c.want)
		}
	}
}

// Each kind lets through everyone, only people you follow, or no one;
// other apps still go by the notification types' switches. Who you follow
// is asked once and remembered; not knowing, a notification gets through.
func TestBlueskyFilter(t *testing.T) {
	const me, friend, stranger = "did:plc:me", "did:plc:friend", "did:plc:stranger"
	var asked atomic.Int32
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if down {
			w.WriteHeader(502)
			return
		}
		other := r.URL.Query().Get("others")
		rel := map[string]string{"did": other}
		if r.URL.Query().Get("actor") == me && other == friend {
			rel["following"] = "at://did:plc:me/app.bsky.graph.follow/1"
		}
		json.NewEncoder(w).Encode(map[string]any{"relationships": []any{rel}})
	}))
	t.Cleanup(srv.Close)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	f := &bskyFilter{reg: reg, rdb: rdb, sc: svc.New(svc.Config{HTTP: srv.Client()}), appView: srv.URL, now: time.Now}
	ctx := context.Background()

	global := registry.DefaultPreferences()
	global.Likes = false // until Bluesky's are saved, likes follow it
	user := &registry.User{DID: me, Preferences: global}
	like := func(from string) bool {
		return f.wants(ctx, user, "app.bsky.feed.like", from, "at://did:plc:me/app.bsky.feed.post/1", classifier.Like)
	}
	reply := func(from string) bool {
		return f.wants(ctx, user, "app.bsky.feed.post", from, "at://did:plc:me/app.bsky.feed.post/1", classifier.Reply)
	}
	if like(friend) {
		t.Fatal("like through with likes off")
	}
	if f.wants(ctx, user, "social.grain.favorite", stranger, "", classifier.Favorite) != global.Likes {
		t.Fatal("another app's favorite didn't follow the switch")
	}

	if err := reg.SetBlueskyPrefs(ctx, me, map[string]string{"like": registry.BlueskyEveryone, "reply": registry.BlueskyFollows}, global); err != nil {
		t.Fatal(err)
	}
	if !like(stranger) {
		t.Fatal("like from anyone held back")
	}
	if !reply(friend) || reply(stranger) {
		t.Fatal("replies: only people you follow")
	}
	before := asked.Load()
	reply(friend)
	reply(stranger)
	if asked.Load() != before {
		t.Fatal("asked again instead of remembering")
	}
	if f.wants(ctx, user, "app.bsky.feed.like", friend, "at://did:plc:me/app.bsky.feed.repost/1", classifier.Like) {
		t.Fatal("like of a repost through: it kept likes' setting from before (off)")
	}

	down = true
	if !reply("did:plc:someone-new") {
		t.Fatal("AppView down: the reply was dropped")
	}
}
