package registry

import (
	"context"
	"os"
	"testing"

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
	if got, _ := r.rdb.Get(ctx, tokenKey("shared")).Result(); got != "did:plc:b" {
		t.Fatalf("token index = %q, want did:plc:b", got)
	}
}
