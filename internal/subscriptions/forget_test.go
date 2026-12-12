package subscriptions

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// Forgetting a subscriber removes its subscriptions, its muted blogs and
// its place among the author's watchers; another subscriber stays.
func TestForgetRemovesASubscriber(t *testing.T) {
	ctx := context.Background()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	m := New(rdb)
	subs, _ := json.Marshal([]BlogSub{{AuthorDID: "did:plc:author", PublicationURI: "at://did:plc:author/pub/1"}})
	rdb.Set(ctx, userSubsKey("did:plc:me"), subs, 0)
	rdb.HSet(ctx, blogPrefsKey("did:plc:me"), "at://did:plc:author/pub/1", "0")
	rdb.SAdd(ctx, authorWatchKey("did:plc:author"), "did:plc:me", "did:plc:other")
	m.watchers["did:plc:author"] = map[string]bool{"did:plc:me": true, "did:plc:other": true}

	if err := m.Forget(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	if n, _ := rdb.Exists(ctx, userSubsKey("did:plc:me"), blogPrefsKey("did:plc:me")).Result(); n != 0 {
		t.Fatalf("%d keys left", n)
	}
	if got := m.GetSubscribers("did:plc:author"); len(got) != 1 || got[0] != "did:plc:other" {
		t.Fatalf("watchers in memory: %v", got)
	}
	if left, _ := rdb.SMembers(ctx, authorWatchKey("did:plc:author")).Result(); len(left) != 1 || left[0] != "did:plc:other" {
		t.Fatalf("watchers in Redis: %v", left)
	}
}
