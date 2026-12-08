package aliases

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const (
	alice = "did:plc:alice"
	bob   = "did:plc:bob"
	repo1 = "did:plc:repo1"
	repo2 = "did:plc:repo2"
)

var sources = []string{"sh.tangled.repo:repoDid", "org.tangled.repo.declaration:repo"}

func newStore(t *testing.T, pds string) (*Store, *redis.Client) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	return New(rdb, func(context.Context, string) string { return pds }, http.DefaultClient, sources), rdb
}

func TestCreatedAndDeleted(t *testing.T) {
	s, _ := newStore(t, "")
	var added, removed []string
	s.OnChange = func(a, r []string) { added = append(added, a...); removed = append(removed, r...) }
	ctx := context.Background()

	s.Created(ctx, alice, "sh.tangled.repo", "courier", json.RawMessage(`{"name":"courier","repoDid":"`+repo1+`"}`))
	a, ok := s.Owner(repo1)
	if !ok || a.Owner != alice || a.Record != "at://"+alice+"/sh.tangled.repo/courier" {
		t.Fatalf("%+v %v", a, ok)
	}
	// Bob can't claim Alice's repo DID.
	s.Created(ctx, bob, "sh.tangled.repo", "fake", json.RawMessage(`{"repoDid":"`+repo1+`"}`))
	if a, _ := s.Owner(repo1); a.Owner != alice {
		t.Fatalf("taken by %s", a.Owner)
	}
	// Other collections and your own DID declare nothing.
	s.Created(ctx, alice, "sh.tangled.feed.star", "x", json.RawMessage(`{"repoDid":"`+repo2+`"}`))
	s.Created(ctx, alice, "sh.tangled.repo", "self", json.RawMessage(`{"repoDid":"`+alice+`"}`))
	if got := s.All(); len(got) != 1 {
		t.Fatalf("%v", got)
	}

	s.Deleted(ctx, alice, "sh.tangled.repo", "courier")
	if _, ok := s.Owner(repo1); ok {
		t.Fatal("still there after the repo was deleted")
	}
	if len(added) != 1 || len(removed) != 1 {
		t.Fatalf("added %v removed %v", added, removed)
	}
}

func TestLoadFromPDSAndResync(t *testing.T) {
	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("collection") {
		case "sh.tangled.repo":
			w.Write([]byte(`{"records":[
				{"uri":"at://did:plc:alice/sh.tangled.repo/a","value":{"repoDid":"did:plc:repo1"}},
				{"uri":"at://did:plc:alice/sh.tangled.repo/old","value":{"name":"no DID yet"}}]}`))
		case "org.tangled.repo.declaration":
			w.Write([]byte(`{"records":[{"uri":"at://did:plc:alice/org.tangled.repo.declaration/b","value":{"repo":"did:plc:repo2"}}]}`))
		default:
			w.Write([]byte(`{"records":[]}`))
		}
	}))
	defer pds.Close()
	s, rdb := newStore(t, pds.URL)
	ctx := context.Background()
	// A repo deleted while Courier wasn't looking goes on reload.
	s.Created(ctx, alice, "sh.tangled.repo", "gone", json.RawMessage(`{"repoDid":"did:plc:gone"}`))

	if err := s.Load(ctx, alice); err != nil {
		t.Fatal(err)
	}
	got := s.Of(alice)
	sort.Strings(got)
	if len(got) != 2 || got[0] != repo1 || got[1] != repo2 {
		t.Fatalf("%v", got)
	}
	if err := s.Load(ctx, alice); err != ErrLoading {
		t.Fatalf("reloaded within the day: %v", err)
	}

	// Another machine sees them at resync.
	other := New(rdb, nil, nil, sources)
	if err := other.Resync(ctx); err != nil {
		t.Fatal(err)
	}
	if a, ok := other.Owner(repo2); !ok || a.Record != "at://did:plc:alice/org.tangled.repo.declaration/b" {
		t.Fatalf("%+v %v", a, ok)
	}
}
