package oauth

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
)

func TestSessionList(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	s := NewSessionStore(rdb)
	ctx := context.Background()

	// A session made before the lists existed is found by the one-time pass.
	rdb.Set(ctx, "session:old", `{"did":"did:plc:a"}`, 0)
	if err := s.IndexExisting(ctx); err != nil {
		t.Fatal(err)
	}
	a, _ := s.CreateSession(ctx, "did:plc:a", "")
	b, _ := s.CreateSession(ctx, "did:plc:a", "")
	web, _ := s.CreateSessionFor(ctx, "did:plc:a", "", true)
	s.CreateSession(ctx, "did:plc:other", "")
	count := func(did string) int {
		t.Helper()
		live, err := s.Live(ctx, did)
		if err != nil {
			t.Fatal(err)
		}
		return len(live)
	}
	if n := count("did:plc:a"); n != 4 {
		t.Fatalf("live = %d, want 4", n)
	}
	if live, _ := s.Live(ctx, "did:plc:a"); !live[registry.SessionHash(web)] || live[registry.SessionHash(a)] {
		t.Fatalf("web marks: %v", live)
	}
	// The pass runs once...
	rdb.Set(ctx, "session:later", `{"did":"did:plc:a"}`, 0)
	s.IndexExisting(ctx)
	if n := count("did:plc:a"); n != 4 {
		t.Fatalf("second pass ran: live = %d", n)
	}
	// ...but a session an older server made is listed when it's next used.
	if _, err := s.GetSession(ctx, "later"); err != nil {
		t.Fatal(err)
	}
	if n := count("did:plc:a"); n != 5 {
		t.Fatalf("read didn't list it: live = %d", n)
	}

	s.DeleteSession(ctx, a)
	s.DeleteSession(ctx, web)
	// An expired session drops out of the count.
	rdb.Del(ctx, "session:old", "session:later")
	if n := count("did:plc:a"); n != 1 {
		t.Fatalf("live = %d, want 1", n)
	}
	if ok, err := s.EndSessionHash(ctx, "did:plc:a", registry.SessionHash(b)); !ok || err != nil {
		t.Fatalf("end by hash: %v %v", ok, err)
	}
	if n := count("did:plc:a"); n != 0 {
		t.Fatalf("live = %d, want 0", n)
	}
	if n := count("did:plc:other"); n != 1 {
		t.Fatalf("other account: %d", n)
	}
}

// A failed scan leaves the pass to run again at the next start.
func TestIndexExistingRetriesAfterFailure(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	s := NewSessionStore(rdb)
	ctx := context.Background()
	mr.SetError("down")
	if err := s.IndexExisting(ctx); err == nil {
		t.Fatal("no error")
	}
	mr.SetError("")
	if n, _ := rdb.Exists(ctx, "did_sessions:indexed").Result(); n != 0 {
		t.Fatal("marker set after a failed pass")
	}
}
