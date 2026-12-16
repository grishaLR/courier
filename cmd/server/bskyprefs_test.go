package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

func TestBlueskyKind(t *testing.T) {
	for _, c := range []struct {
		collection string
		viaRepost  bool
		t          classifier.NotificationType
		want       string
	}{
		{"app.bsky.feed.like", false, classifier.Like, "like"},
		{"app.bsky.feed.like", true, classifier.Like, "likeViaRepost"},
		{"app.bsky.feed.repost", false, classifier.Repost, "repost"},
		{"app.bsky.feed.repost", true, classifier.Repost, "repostViaRepost"},
		{"app.bsky.graph.follow", false, classifier.Follow, "follow"},
		{"app.bsky.feed.post", false, classifier.Reply, "reply"},
		{"app.bsky.feed.post", false, classifier.Mention, "mention"},
		{"app.bsky.feed.post", false, classifier.Quote, "quote"},
		{"app.bsky.feed.post", false, classifier.Thread, ""},      // a thread you follow: that's the choice
		{"social.grain.favorite", false, classifier.Favorite, ""}, // not Bluesky
	} {
		if got := blueskyKind(c.collection, c.viaRepost, c.t); got != c.want {
			t.Errorf("%s via=%v %s: got %q, want %q", c.collection, c.viaRepost, c.t, got, c.want)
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
	f := &bskyFilter{reg: reg, rdb: rdb, sc: svc.New(svc.Config{HTTP: srv.Client()}), appView: srv.URL}
	ctx := context.Background()

	global := registry.DefaultPreferences()
	global.Likes = false // until Bluesky's are saved, likes follow it
	user := &registry.User{DID: me, Preferences: global}
	like := func(from string) bool {
		return f.wants(ctx, user, "app.bsky.feed.like", from, false, classifier.Like)
	}
	reply := func(from string) bool {
		return f.wants(ctx, user, "app.bsky.feed.post", from, false, classifier.Reply)
	}
	if like(friend) {
		t.Fatal("like through with likes off")
	}
	if f.wants(ctx, user, "social.grain.favorite", stranger, false, classifier.Favorite) != global.Likes {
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
	if f.wants(ctx, user, "app.bsky.feed.like", friend, true, classifier.Like) {
		t.Fatal("like of a repost through: it kept likes' setting from before (off)")
	}

	down = true
	if !reply("did:plc:someone-new") {
		t.Fatal("AppView down: the reply was dropped")
	}
}
