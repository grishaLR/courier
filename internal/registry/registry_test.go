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

func TestRemoveByTokenClearsCurrentToken(t *testing.T) {
	ctx := context.Background()
	r := testRegistry(t)
	if err := r.Register(ctx, &User{DID: "did:plc:a", DeviceToken: "https://up/e1", Platform: "unifiedpush", PushP256dh: "k", PushAuth: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := r.RemoveByToken(ctx, "https://up/e1"); err != nil {
		t.Fatal(err)
	}
	u, _ := r.GetUser(ctx, "did:plc:a")
	if u.DeviceToken != "" || u.PushP256dh != "" || u.PushAuth != "" {
		t.Fatalf("not cleared: %+v", u)
	}
	if n, _ := r.rdb.Exists(ctx, tokenKey("https://up/e1")).Result(); n != 0 {
		t.Fatal("token index not removed")
	}
}

func TestRemoveByTokenKeepsNewerToken(t *testing.T) {
	ctx := context.Background()
	r := testRegistry(t)
	r.Register(ctx, &User{DID: "did:plc:a", DeviceToken: "https://up/e1", Platform: "unifiedpush", PushP256dh: "k", PushAuth: "a"})
	// The user re-registers before the failed send for e1 is processed.
	r.UpdatePushTarget(ctx, "did:plc:a", "https://up/e2", "unifiedpush", "k2", "a2")
	if err := r.RemoveByToken(ctx, "https://up/e1"); err != nil {
		t.Fatal(err)
	}
	u, _ := r.GetUser(ctx, "did:plc:a")
	if u.DeviceToken != "https://up/e2" || u.PushP256dh != "k2" {
		t.Fatalf("newer target was cleared: %+v", u)
	}
}

func TestUnregisterDeletesAllUserData(t *testing.T) {
	ctx := context.Background()
	r := testRegistry(t)
	did := "did:plc:gone"
	if err := r.Register(ctx, &User{DID: did, DeviceToken: "tok-1", Platform: "ios"}); err != nil {
		t.Fatal(err)
	}
	r.rdb.RPush(ctx, notifKey(did), "{}")
	r.rdb.HSet(ctx, appPrefsKey(did), "app.bsky", "1")
	r.rdb.Set(ctx, preferredAppsKey(did), "[]", 0)
	r.rdb.SAdd(ctx, pinnedAppsKey(did), "app.bsky")
	r.rdb.Set(ctx, userCatalogKey(did), "[]", 0)
	// Another account's data must survive.
	if err := r.Register(ctx, &User{DID: "did:plc:other", DeviceToken: "tok-2", Platform: "ios"}); err != nil {
		t.Fatal(err)
	}

	if err := r.Unregister(ctx, did); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{userKey(did), notifKey(did), appPrefsKey(did), preferredAppsKey(did),
		pinnedAppsKey(did), userCatalogKey(did), tokenKey("tok-1")} {
		if n, _ := r.rdb.Exists(ctx, k).Result(); n != 0 {
			t.Errorf("%s survived unregister", k)
		}
	}
	if ok, _ := r.rdb.SIsMember(ctx, "watched_dids", did).Result(); ok {
		t.Error("still watched")
	}
	if n, _ := r.rdb.Exists(ctx, userKey("did:plc:other"), tokenKey("tok-2")).Result(); n != 2 {
		t.Error("other account's data was deleted")
	}
}

func TestUnregisterKeepsTokenNowOwnedByAnotherAccount(t *testing.T) {
	ctx := context.Background()
	r := testRegistry(t)
	r.Register(ctx, &User{DID: "did:plc:a", DeviceToken: "shared", Platform: "ios"})
	// The device signed into another account, which re-pointed the token.
	r.Register(ctx, &User{DID: "did:plc:b", DeviceToken: "shared", Platform: "ios"})
	if err := r.Unregister(ctx, "did:plc:a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.rdb.SMembers(ctx, tokenKey("shared")).Result(); len(got) != 1 || got[0] != "did:plc:b" {
		t.Fatalf("token index = %q, want did:plc:b", got)
	}
}

func TestOneDeviceManyAccounts(t *testing.T) {
	ctx := context.Background()
	r := testRegistry(t)
	for _, did := range []string{"did:plc:a", "did:plc:b", "did:plc:c"} {
		r.Register(ctx, &User{DID: did, DeviceToken: "phone", Platform: "ios"})
	}
	if n := r.AccountsOnDevice(ctx, "phone"); n != 3 {
		t.Fatalf("accounts on device = %d", n)
	}
	// One account signs out on the phone: the others keep their pushes.
	if err := r.RemoveTokenFor(ctx, "phone", "did:plc:b"); err != nil {
		t.Fatal(err)
	}
	if u, _ := r.GetUser(ctx, "did:plc:b"); u.DeviceToken != "" {
		t.Fatal("b still has the token")
	}
	if u, _ := r.GetUser(ctx, "did:plc:a"); u.DeviceToken != "phone" {
		t.Fatal("a lost the token")
	}
	if n := r.AccountsOnDevice(ctx, "phone"); n != 2 {
		t.Fatalf("accounts on device = %d", n)
	}
	// The token goes bad: every account on it is cleared.
	if err := r.RemoveByToken(ctx, "phone"); err != nil {
		t.Fatal(err)
	}
	for _, did := range []string{"did:plc:a", "did:plc:c"} {
		if u, _ := r.GetUser(ctx, did); u.DeviceToken != "" {
			t.Fatalf("%s still has the token", did)
		}
	}
}

func TestLegacyTokenIndexIsCleared(t *testing.T) {
	ctx := context.Background()
	r := testRegistry(t)
	r.rdb.HSet(ctx, userKey("did:plc:old"), "did", "did:plc:old", "deviceToken", "t")
	r.rdb.Set(ctx, legacyTokenKey("t"), "did:plc:old", 0)
	if err := r.RemoveByToken(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	if u, _ := r.GetUser(ctx, "did:plc:old"); u.DeviceToken != "" {
		t.Fatal("legacy-indexed token not cleared")
	}
	if n, _ := r.rdb.Exists(ctx, legacyTokenKey("t")).Result(); n != 0 {
		t.Fatal("legacy index left behind")
	}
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

// Signing in on a device with no push token (a simulator, or push not
// allowed yet) kept the account's other device from getting pushes.
func TestRegisterWithoutTokenKeepsTheStoredOne(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	phone := &User{DID: "did:plc:keep", Handle: "a.test", DeviceToken: "abcdef0123", Platform: "ios", Preferences: DefaultPreferences()}
	if err := r.Register(ctx, phone); err != nil {
		t.Fatal(err)
	}
	sim := &User{DID: "did:plc:keep", Handle: "a.test", Platform: "android", Preferences: DefaultPreferences()}
	if err := r.Register(ctx, sim); err != nil {
		t.Fatal(err)
	}
	u, err := r.GetUser(ctx, "did:plc:keep")
	if err != nil || u == nil || u.DeviceToken != "abcdef0123" || u.Platform != "ios" {
		t.Fatalf("token or platform lost: %+v %v", u, err)
	}
	// A device that has a token still takes over.
	other := &User{DID: "did:plc:keep", Handle: "a.test", DeviceToken: "fcm:xyz", Platform: "android", Preferences: DefaultPreferences()}
	r.Register(ctx, other)
	if u, _ := r.GetUser(ctx, "did:plc:keep"); u.DeviceToken != "fcm:xyz" || u.Platform != "android" {
		t.Fatalf("new token not stored: %+v", u)
	}
	// A first sign-in without a token is still registered.
	r.Register(ctx, &User{DID: "did:plc:fresh", Handle: "b.test", Preferences: DefaultPreferences()})
	if u, _ := r.GetUser(ctx, "did:plc:fresh"); u == nil || u.DeviceToken != "" {
		t.Fatalf("fresh: %+v", u)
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
	if err := r.Register(ctx, &User{DID: "did:plc:prefs", Handle: "a.test", DeviceToken: "abcdef", Platform: "ios", Preferences: chosen}); err != nil {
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
