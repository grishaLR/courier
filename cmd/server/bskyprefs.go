package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// followsFor is how long whether someone follows another is remembered.
const followsFor = 10 * time.Minute

// bskyFilter applies the Bluesky settings: for each kind of Bluesky
// notification, everyone, only people you follow, or no one.
type bskyFilter struct {
	reg     *registry.Registry
	rdb     *redis.Client
	sc      *svc.Client
	appView string
	now     func() time.Time
}

// blueskyKind is the kind of Bluesky notification (a key of
// registry.BlueskyKinds), or "" for one that isn't Bluesky's or has no
// setting of its own (a reply further down a thread you follow).
func blueskyKind(collection, subjectURI string, t classifier.NotificationType) string {
	if !strings.HasPrefix(collection, "app.bsky.") {
		return ""
	}
	// What a like or repost is of: your repost (its subject) or your post.
	viaRepost := strings.Contains(subjectURI, "/app.bsky.feed.repost/")
	switch t {
	case classifier.Like:
		if viaRepost {
			return "likeViaRepost"
		}
		return "like"
	case classifier.Repost:
		if viaRepost {
			return "repostViaRepost"
		}
		return "repost"
	case classifier.Follow:
		return "follow"
	case classifier.Reply:
		return "reply"
	case classifier.Mention:
		return "mention"
	case classifier.Quote:
		return "quote"
	}
	return ""
}

// wants says whether user wants this notification: for Bluesky, by its
// kind's setting; for any other app, by the notification types' switches.
func (f *bskyFilter) wants(ctx context.Context, user *registry.User, collection, from, subjectURI string, t classifier.NotificationType) bool {
	kind := blueskyKind(collection, subjectURI, t)
	if kind == "" {
		return wantsNotification(user.Preferences, t)
	}
	prefs, err := f.reg.BlueskyPrefs(ctx, user.DID, user.Preferences)
	if err != nil {
		return wantsNotification(user.Preferences, t) // can't tell: as before
	}
	switch prefs[kind] {
	case registry.BlueskyOff:
		return false
	case registry.BlueskyFollows:
		return f.follows(ctx, user.DID, from)
	}
	return true
}

// follows says whether did follows other, remembered a while. Not knowing
// (the AppView down), it says yes: an outage costs detail, never a
// notification.
func (f *bskyFilter) follows(ctx context.Context, did, other string) bool {
	if other == "" || other == did {
		return true
	}
	key := fmt.Sprintf("bsky_follows:%s:%s", did, other)
	if v, err := f.rdb.Get(ctx, key).Result(); err == nil {
		return v == "1"
	}
	q := url.Values{"actor": {did}, "others": {other}}
	var res struct {
		Relationships []struct {
			DID       string `json:"did"`
			Following string `json:"following"`
		} `json:"relationships"`
	}
	if err := f.sc.GetJSON(ctx, svc.AppView, f.appView+"/xrpc/app.bsky.graph.getRelationships?"+q.Encode(), &res); err != nil {
		return true
	}
	follows := false
	for _, r := range res.Relationships {
		if r.DID == other && r.Following != "" {
			follows = true
		}
	}
	v := "0"
	if follows {
		v = "1"
	}
	f.rdb.Set(ctx, key, v, followsFor)
	return follows
}
