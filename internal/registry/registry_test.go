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
