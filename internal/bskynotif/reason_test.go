package bskynotif

import (
	"testing"

	"github.com/grishalr/courier-social/internal/classifier"
)

// Bluesky's reason says when a like or repost came through the person's
// repost: Courier's Bluesky settings tell those apart.
func TestViaRepostFromReason(t *testing.T) {
	for reason, want := range map[string]struct {
		t   classifier.NotificationType
		via bool
	}{
		"like":              {classifier.Like, false},
		"like-via-repost":   {classifier.Like, true},
		"repost":            {classifier.Repost, false},
		"repost-via-repost": {classifier.Repost, true},
		"follow":            {classifier.Follow, false},
	} {
		it := mapItem("did:plc:me", "at://did:plc:them/app.bsky.feed.like/1", reason, "at://did:plc:me/app.bsky.feed.repost/1", "did:plc:them", nil)
		if it == nil || it.Notif.Type != want.t || it.Notif.ViaRepost != want.via {
			t.Errorf("%s: %+v", reason, it)
		}
	}
}
