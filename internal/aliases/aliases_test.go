package aliases

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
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

// fakeNet is every PDS and knot: records by "did/collection/rkey", and
// listRecords pages by "did/collection".
type fakeNet struct {
	mu      sync.Mutex
	records map[string]string
}

func (f *fakeNet) set(key, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if value == "" {
		delete(f.records, key)
	} else {
		f.records[key] = value
	}
}

func (f *fakeNet) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	switch r.URL.Path {
	case "/xrpc/com.atproto.repo.getRecord":
		v, ok := f.records[q.Get("repo")+"/"+q.Get("collection")+"/"+q.Get("rkey")]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"RecordNotFound"}`))
			return
		}
		w.Write([]byte(`{"value":` + v + `}`))
	case "/xrpc/com.atproto.repo.listRecords":
		prefix := q.Get("repo") + "/" + q.Get("collection") + "/"
		var recs []map[string]any
		for k, v := range f.records {
			if len(k) > len(prefix) && k[:len(prefix)] == prefix {
				recs = append(recs, map[string]any{"uri": "at://" + k, "value": json.RawMessage(v)})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"records": recs})
	}
}

func manifest(owner string) string { return `{"declaration":{"name":"x","owner":"` + owner + `"}}` }

func newStore(t *testing.T) (*Store, *fakeNet, *redis.Client) {
	net := &fakeNet{records: map[string]string{}}
	srv := httptest.NewServer(net)
	t.Cleanup(srv.Close)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	return New(rdb, func(context.Context, string) string { return srv.URL }, srv.Client(), sources), net, rdb
}

func TestWrittenUpdatedAndDeleted(t *testing.T) {
	s, _, _ := newStore(t)
	var added, removed []string
	s.OnChange = func(a, r []string) { added = append(added, a...); removed = append(removed, r...) }
	ctx := context.Background()

	// An existing repo, then given a DID by an update.
	s.Written(ctx, alice, "sh.tangled.repo", "courier", json.RawMessage(`{"name":"courier"}`))
	if len(s.All()) != 0 {
		t.Fatal(s.All())
	}
	s.Written(ctx, alice, "sh.tangled.repo", "courier", json.RawMessage(`{"name":"courier","repoDid":"`+repo1+`"}`))
	a, ok := s.Owner(repo1)
	if !ok || a.Owner != alice || a.Record != "at://"+alice+"/sh.tangled.repo/courier" {
		t.Fatalf("%+v %v", a, ok)
	}
	// An update changing the DID drops the old one.
	s.Written(ctx, alice, "sh.tangled.repo", "courier", json.RawMessage(`{"repoDid":"`+repo2+`"}`))
	if _, ok := s.Owner(repo1); ok {
		t.Fatal("old DID still mapped after the update")
	}
	if a, _ := s.Owner(repo2); a.Owner != alice {
		t.Fatalf("%+v", a)
	}
	// Other collections and your own DID declare nothing.
	s.Written(ctx, alice, "sh.tangled.feed.star", "x", json.RawMessage(`{"repoDid":"did:plc:other"}`))
	s.Written(ctx, alice, "sh.tangled.repo", "self", json.RawMessage(`{"repoDid":"`+alice+`"}`))
	if got := s.All(); len(got) != 1 {
		t.Fatalf("%v", got)
	}

	s.Deleted(ctx, alice, "sh.tangled.repo", "courier")
	if len(s.All()) != 0 {
		t.Fatal("still there after the repo was deleted")
	}
	if len(added) != 2 || len(removed) != 2 {
		t.Fatalf("added %v removed %v", added, removed)
	}
}

// Someone declaring another person's repo DID doesn't get its stars.
func TestClaimsAreChecked(t *testing.T) {
	ctx := context.Background()

	t.Run("manifest names someone else", func(t *testing.T) {
		s, net, _ := newStore(t)
		net.set(repo1+"/org.tangled.repo.manifest/self", manifest(alice))
		s.Written(ctx, bob, "sh.tangled.repo", "fake", json.RawMessage(`{"repoDid":"`+repo1+`"}`))
		if _, ok := s.Owner(repo1); ok {
			t.Fatal("bob claimed a repo whose manifest names alice")
		}
	})

	t.Run("proven owner takes it from an unproven claim", func(t *testing.T) {
		s, net, _ := newStore(t)
		net.set(bob+"/sh.tangled.repo/fake", `{"repoDid":"`+repo1+`"}`)
		s.Written(ctx, bob, "sh.tangled.repo", "fake", json.RawMessage(`{"repoDid":"`+repo1+`"}`))
		if a, _ := s.Owner(repo1); a.Owner != bob || a.Verified {
			t.Fatalf("no manifest yet: %+v", a)
		}
		net.set(repo1+"/org.tangled.repo.manifest/self", manifest(alice))
		s.Written(ctx, alice, "sh.tangled.repo", "real", json.RawMessage(`{"repoDid":"`+repo1+`"}`))
		if a, _ := s.Owner(repo1); a.Owner != alice || !a.Verified {
			t.Fatalf("%+v", a)
		}
		if got := s.Of(bob); len(got) != 0 {
			t.Fatalf("bob still lists %v", got)
		}
	})

	t.Run("no manifest: first claim holds while its record does", func(t *testing.T) {
		s, net, _ := newStore(t)
		net.set(alice+"/sh.tangled.repo/a", `{"repoDid":"`+repo1+`"}`)
		s.Written(ctx, alice, "sh.tangled.repo", "a", json.RawMessage(`{"repoDid":"`+repo1+`"}`))
		s.Written(ctx, bob, "sh.tangled.repo", "b", json.RawMessage(`{"repoDid":"`+repo1+`"}`))
		if a, _ := s.Owner(repo1); a.Owner != alice {
			t.Fatalf("taken while alice's record still declares it: %+v", a)
		}
		net.set(alice+"/sh.tangled.repo/a", "") // gone without Courier seeing the delete
		s.Written(ctx, bob, "sh.tangled.repo", "b", json.RawMessage(`{"repoDid":"`+repo1+`"}`))
		if a, _ := s.Owner(repo1); a.Owner != bob {
			t.Fatalf("stale claim kept: %+v", a)
		}
	})
}

func TestLoadSweepAndResync(t *testing.T) {
	s, net, rdb := newStore(t)
	ctx := context.Background()
	net.set(alice+"/sh.tangled.repo/a", `{"repoDid":"`+repo1+`"}`)
	net.set(alice+"/sh.tangled.repo/old", `{"name":"no DID yet"}`)
	net.set(alice+"/org.tangled.repo.declaration/b", `{"repo":"`+repo2+`"}`)
	// A repo deleted while Courier wasn't looking goes on reload.
	s.Written(ctx, alice, "sh.tangled.repo", "gone", json.RawMessage(`{"repoDid":"did:plc:gone"}`))

	s.sweep(ctx, func() []string { return []string{alice} })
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
	if a, ok := other.Owner(repo2); !ok || a.Record != "at://"+alice+"/org.tangled.repo.declaration/b" {
		t.Fatalf("%+v %v", a, ok)
	}
}
