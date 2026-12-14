package registry

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Needs a disposable Redis: REDIS_TEST_ADDR=localhost:6399 go test ./internal/registry
func testRegistry(t *testing.T) *Registry {
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("REDIS_TEST_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { rdb.FlushDB(context.Background()); rdb.Close() })
	return New(rdb)
}

func TestReplaceNotificationFindsItAfterNewOnes(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	did := "did:plc:me"
	r.StoreNotification(ctx, did, map[string]any{"uri": "at://a", "fromName": ""})
	r.StoreNotification(ctx, did, map[string]any{"uri": "at://b"})
	r.StoreNotification(ctx, did, map[string]any{"uri": "at://c"})
	ok, err := r.ReplaceNotification(ctx, did, "at://a", map[string]any{"uri": "at://a", "fromName": "Alice"})
	if err != nil || !ok {
		t.Fatalf("replace: %v %v", ok, err)
	}
	raw, _ := r.FindNotification(ctx, did, "at://a")
	if !strings.Contains(string(raw), "Alice") {
		t.Fatalf("got %s", raw)
	}
	all, _ := r.GetNotifications(ctx, did)
	if len(all) != 3 || !strings.Contains(string(all[0]), "at://c") {
		t.Fatalf("order changed: %s", all)
	}
	if ok, _ := r.ReplaceNotification(ctx, did, "at://gone", map[string]any{"uri": "at://gone"}); ok {
		t.Fatal("replaced one that isn't there")
	}
	if raw, _ := r.FindNotification(ctx, did, "at://gone"); raw != nil {
		t.Fatal("found one that isn't there")
	}
}

func TestDeleteNotificationByURI(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	did := "did:plc:me"
	r.StoreNotification(ctx, did, map[string]any{"uri": "at://a"})
	r.StoreNotification(ctx, did, map[string]any{"uri": "at://b"})
	// Rewritten (filled in) after the app read it: still deleted.
	r.ReplaceNotification(ctx, did, "at://a", map[string]any{"uri": "at://a", "fromName": "Alice"})
	if err := r.DeleteNotification(ctx, did, "at://a"); err != nil {
		t.Fatal(err)
	}
	all, _ := r.GetNotifications(ctx, did)
	if len(all) != 1 || !strings.Contains(string(all[0]), "at://b") {
		t.Fatalf("left %s", all)
	}
}

func TestUnmarkKeepsAUserMarkedDuringTheSweep(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	r.MarkIncomplete(ctx, "did:plc:old")
	time.Sleep(5 * time.Millisecond)
	started := time.Now()
	time.Sleep(5 * time.Millisecond)
	r.MarkIncomplete(ctx, "did:plc:new")
	r.UnmarkIncomplete(ctx, "did:plc:old", started)
	r.UnmarkIncomplete(ctx, "did:plc:new", started)
	if users, _ := r.IncompleteUsers(ctx); len(users) != 1 || users[0] != "did:plc:new" {
		t.Fatalf("marked: %v", users)
	}
}

func TestInsertNotificationByTime(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	did := "did:plc:me"
	r.StoreNotification(ctx, did, map[string]any{"uri": "at://old", "createdAt": "2026-12-01T10:00:00Z"})
	r.StoreNotification(ctx, did, map[string]any{"uri": "at://new", "createdAt": "2026-12-07T10:00:00Z"})
	r.InsertNotificationByTime(ctx, did, "2026-12-03T10:00:00Z", map[string]any{"uri": "at://mid", "createdAt": "2026-12-03T10:00:00Z"})
	r.InsertNotificationByTime(ctx, did, "2026-11-01T10:00:00Z", map[string]any{"uri": "at://oldest", "createdAt": "2026-11-01T10:00:00Z"})
	all, _ := r.GetNotifications(ctx, did)
	var order []string
	for _, v := range all {
		var n struct {
			URI string `json:"uri"`
		}
		json.Unmarshal(v, &n)
		order = append(order, n.URI)
	}
	if strings.Join(order, " ") != "at://new at://mid at://old at://oldest" {
		t.Fatalf("order %v", order)
	}
}

// Signing in sends no preferences: the account keeps the ones it chose,
// and a new account starts with the defaults.
func TestRegisterWithoutPreferencesKeepsTheStoredOnes(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	chosen := DefaultPreferences()
	chosen.Likes = false
	chosen.Reposts = false
	if err := r.Register(ctx, &User{DID: "did:plc:prefs", Handle: "a.test", Preferences: chosen}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(ctx, &User{DID: "did:plc:prefs", Handle: "a.test", Preferences: DefaultPreferences(), KeepPreferences: true}); err != nil {
		t.Fatal(err)
	}
	if u, _ := r.GetUser(ctx, "did:plc:prefs"); u == nil || u.Preferences.Likes || u.Preferences.Reposts || !u.Preferences.Replies {
		t.Fatalf("preferences reset: %+v", u)
	}
	// Sent on purpose, they're stored.
	r.Register(ctx, &User{DID: "did:plc:prefs", Handle: "a.test", Preferences: DefaultPreferences()})
	if u, _ := r.GetUser(ctx, "did:plc:prefs"); !u.Preferences.Likes {
		t.Fatalf("explicit preferences not stored: %+v", u.Preferences)
	}
	// A new account gets the defaults.
	r.Register(ctx, &User{DID: "did:plc:newprefs", Handle: "b.test", Preferences: DefaultPreferences(), KeepPreferences: true})
	if u, _ := r.GetUser(ctx, "did:plc:newprefs"); u == nil || u.Preferences != DefaultPreferences() {
		t.Fatalf("new account: %+v", u)
	}
}

func TestSetAppPreferencesMerges(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	did := "did:plc:me"
	if err := r.SetAppPreferences(ctx, did, map[string]bool{"app.bsky": true, "sh.tangled": false}); err != nil {
		t.Fatal(err)
	}
	// A partial save (or an empty one, from an app that failed to load)
	// keeps the rest.
	if err := r.SetAppPreferences(ctx, did, map[string]bool{"social.grain": true}); err != nil {
		t.Fatal(err)
	}
	if err := r.SetAppPreferences(ctx, did, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	got, err := r.GetAppPreferences(ctx, did)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"app.bsky": true, "sh.tangled": false, "social.grain": true}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %v, want %v", k, got[k], v)
		}
	}
	if ttl := r.rdb.TTL(ctx, appPrefsKey(did)).Val(); ttl <= 0 {
		t.Errorf("no expiry kept: %v", ttl)
	}
}

func TestSetAppPreferencesOverStoredNull(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	did := "did:plc:me"
	// What the old whole-map save stored for a null body.
	r.rdb.Set(ctx, appPrefsKey(did), "null", 0)
	if err := r.SetAppPreferences(ctx, did, map[string]bool{"app.bsky": false}); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.GetAppPreferences(ctx, did); len(got) != 1 || got["app.bsky"] {
		t.Errorf("got %v", got)
	}
}
