package oauth

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestCheckURL(t *testing.T) {
	for _, u := range []string{"http://pds.example", "ftp://pds.example", "https://user:pw@pds.example", "not a url", ""} {
		if checkURL("PDS", u) == nil {
			t.Errorf("%q accepted", u)
		}
	}
	if err := checkURL("PDS", "https://pds.example"); err != nil {
		t.Errorf("https rejected: %v", err)
	}
}

func TestCheckAuthServerRejectsPlainHTTPEndpoints(t *testing.T) {
	m := &AuthServerMetadata{
		AuthorizationEndpoint: "https://as.example/authorize",
		TokenEndpoint:         "https://as.example/token",
		PAREndpoint:           "https://as.example/par",
		RevocationEndpoint:    "http://10.0.0.5/revoke",
	}
	if checkAuthServer(m) == nil {
		t.Fatal("http revocation endpoint accepted")
	}
	m.RevocationEndpoint = ""
	if err := checkAuthServer(m); err != nil {
		t.Fatalf("valid metadata rejected: %v", err)
	}
}

func TestSessionRenewsOnUseAndCapsAge(t *testing.T) {
	mr := miniredis.RunT(t)
	s := NewSessionStore(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	ctx := context.Background()
	tok, err := s.CreateSession(ctx, "did:plc:a", "a.test")
	if err != nil {
		t.Fatal(err)
	}
	mr.FastForward(6 * 24 * time.Hour)
	if _, err := s.GetSession(ctx, tok); err != nil {
		t.Fatal(err)
	}
	mr.FastForward(6 * 24 * time.Hour) // 12 days after sign-in, 6 since last use
	if _, err := s.GetSession(ctx, tok); err != nil {
		t.Fatalf("session used within the idle window expired: %v", err)
	}
	mr.FastForward(8 * 24 * time.Hour)
	if _, err := s.GetSession(ctx, tok); err == nil {
		t.Fatal("idle session still valid")
	}

	// A session past the absolute cap is refused even if recently used.
	old, _ := json.Marshal(Session{DID: "did:plc:a", CreatedAt: time.Now().Add(-91 * 24 * time.Hour)})
	mr.Set("session:old", string(old))
	if _, err := s.GetSession(ctx, "old"); err == nil {
		t.Fatal("session past max age accepted")
	}
}

func TestJWKCoordinatesAreFullLength(t *testing.T) {
	for i := 0; i < 1000; i++ {
		key, err := GenerateDPoPKey()
		if err != nil {
			t.Fatal(err)
		}
		jwk := JWK(key)
		for _, c := range []string{"x", "y"} {
			if b, _ := base64URLDecode(jwk[c]); len(b) != 32 {
				t.Fatalf("%s is %d bytes", c, len(b))
			}
		}
	}
}
