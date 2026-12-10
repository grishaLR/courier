package detailslink

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestRoundTrip(t *testing.T) {
	s := New([]byte("0123456789abcdef0123456789abcdef"))
	tok := s.Sign("did:plc:me", "at://did:plc:them/app.bsky.feed.post/1", "dev-1")
	c, err := s.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	if c.DID != "did:plc:me" || c.URI != "at://did:plc:them/app.bsky.feed.post/1" || c.Device != "dev-1" {
		t.Fatalf("claims %+v", c)
	}
	if strings.ContainsAny(tok, "+/=?&") {
		t.Fatalf("token isn't URL-safe: %s", tok)
	}
}

func TestNoDevice(t *testing.T) {
	s := New([]byte("0123456789abcdef"))
	c, err := s.Verify(s.Sign("did:plc:me", "at://x/y/z", ""))
	if err != nil || c.Device != "" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestTampered(t *testing.T) {
	s := New([]byte("0123456789abcdef"))
	tok := s.Sign("did:plc:me", "at://x/y/z", "d")
	other := New([]byte("fedcba9876543210")).Sign("did:plc:other", "at://x/y/z", "d")
	body, _, _ := strings.Cut(other, ".")
	_, sig, _ := strings.Cut(tok, ".")
	for _, bad := range []string{body + "." + sig, other, "", "abc", tok + "x", "." + sig} {
		if _, err := s.Verify(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestExpired(t *testing.T) {
	now := time.Now()
	s := New([]byte("0123456789abcdef"))
	s.now = func() time.Time { return now }
	tok := s.Sign("did:plc:me", "at://x/y/z", "d")
	s.now = func() time.Time { return now.Add(TTL + time.Second) }
	if _, err := s.Verify(tok); err != ErrExpired {
		t.Fatalf("got %v", err)
	}
}

func TestLoadSharesKey(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	ctx := context.Background()
	a, err := Load(ctx, rdb)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Load(ctx, rdb)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Verify(a.Sign("did:plc:me", "at://x/y/z", "d")); err != nil {
		t.Fatalf("second machine can't read the first's link: %v", err)
	}
}
