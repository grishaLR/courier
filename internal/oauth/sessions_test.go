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
	s.CreateSession(ctx, "did:plc:other", "")
	if n, _ := s.LiveSessions(ctx, "did:plc:a"); n != 3 {
		t.Fatalf("live = %d, want 3", n)
	}
	// The pass runs once.
	rdb.Set(ctx, "session:later", `{"did":"did:plc:a"}`, 0)
	s.IndexExisting(ctx)
	if n, _ := s.LiveSessions(ctx, "did:plc:a"); n != 3 {
		t.Fatalf("second pass ran: live = %d", n)
	}

	s.DeleteSession(ctx, a)
	// An expired session drops out of the count.
	rdb.Del(ctx, "session:old")
	if n, _ := s.LiveSessions(ctx, "did:plc:a"); n != 1 {
		t.Fatalf("live = %d, want 1", n)
	}
	if ok, err := s.EndSessionHash(ctx, "did:plc:a", registry.SessionHash(b)); !ok || err != nil {
		t.Fatalf("end by hash: %v %v", ok, err)
	}
	if n, _ := s.LiveSessions(ctx, "did:plc:a"); n != 0 {
		t.Fatalf("live = %d, want 0", n)
	}
	if n, _ := s.LiveSessions(ctx, "did:plc:other"); n != 1 {
		t.Fatalf("other account: %d", n)
	}
}
