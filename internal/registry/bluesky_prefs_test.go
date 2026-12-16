package registry

import (
	"context"
	"testing"
)

// Until one is saved, each kind follows its notification type's switch.
// The first save keeps every kind as it was shown, so the switches no
// longer move Bluesky's; later saves keep the rest.
func TestBlueskyPrefs(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	did := "did:plc:me"
	global := DefaultPreferences()
	global.Likes = false

	got, err := r.BlueskyPrefs(ctx, did, global)
	if err != nil {
		t.Fatal(err)
	}
	if got["like"] != BlueskyOff || got["likeViaRepost"] != BlueskyOff || got["reply"] != BlueskyEveryone {
		t.Fatalf("defaults: %v", got)
	}

	if err := r.SetBlueskyPrefs(ctx, did, map[string]string{"reply": BlueskyFollows}, global); err != nil {
		t.Fatal(err)
	}
	global.Likes = true // switched back on: Bluesky's stay as saved
	if err := r.SetBlueskyPrefs(ctx, did, map[string]string{"quote": BlueskyOff}, global); err != nil {
		t.Fatal(err)
	}
	got, _ = r.BlueskyPrefs(ctx, did, global)
	want := map[string]string{
		"like": BlueskyOff, "likeViaRepost": BlueskyOff, "repost": BlueskyEveryone, "repostViaRepost": BlueskyEveryone,
		"follow": BlueskyEveryone, "reply": BlueskyFollows, "mention": BlueskyEveryone, "quote": BlueskyOff,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}

	for _, bad := range []map[string]string{{"like": "sometimes"}, {"dm": BlueskyOff}} {
		if err := r.SetBlueskyPrefs(ctx, did, bad, global); err == nil {
			t.Errorf("%v saved", bad)
		}
	}
}
