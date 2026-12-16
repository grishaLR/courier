package registry

import (
	"context"
	"errors"
	"sync"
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
		if err := r.SetBlueskyPrefs(ctx, did, bad, global); !errors.Is(err, ErrBadBlueskyPref) {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

// Two first saves at once (two menus changed quickly) keep both changes:
// neither's defaults overwrite the other's.
func TestBlueskyFirstSavesAtOnce(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	global := DefaultPreferences()
	for i := 0; i < 20; i++ {
		did := "did:plc:race" + string(rune('a'+i))
		var wg sync.WaitGroup
		for _, kind := range []string{"reply", "quote"} {
			wg.Add(1)
			go func(kind string) {
				defer wg.Done()
				if err := r.SetBlueskyPrefs(ctx, did, map[string]string{kind: BlueskyOff}, global); err != nil {
					t.Error(err)
				}
			}(kind)
		}
		wg.Wait()
		got, _ := r.BlueskyPrefs(ctx, did, global)
		if got["reply"] != BlueskyOff || got["quote"] != BlueskyOff || got["like"] != BlueskyEveryone {
			t.Fatalf("%s: %v", did, got)
		}
	}
}
