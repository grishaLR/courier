package blocks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/redis/go-redis/v9"
)

// Needs a disposable Redis: REDIS_TEST_ADDR=localhost:6399 go test ./internal/blocks
func testStore(t *testing.T, pds string) *Store {
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("REDIS_TEST_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { rdb.FlushDB(context.Background()); rdb.Close() })
	return New(rdb, func(context.Context, string) string { return pds }, http.DefaultClient)
}

func blockRecord(subject string) json.RawMessage {
	b, _ := json.Marshal(map[string]string{"$type": Collection, "subject": subject, "createdAt": "2026-01-01T00:00:00Z"})
	return b
}

func TestLoadPagesThroughRepo(t *testing.T) {
	// Two pages: did:plc:a and did:plc:b, then did:plc:c.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("collection") != Collection {
			http.Error(w, "bad collection", 400)
			return
		}
		type rec struct {
			URI   string          `json:"uri"`
			Value json.RawMessage `json:"value"`
		}
		var out struct {
			Records []rec  `json:"records"`
			Cursor  string `json:"cursor,omitempty"`
		}
		if r.URL.Query().Get("cursor") == "" {
			out.Records = []rec{{"at://did:plc:me/" + Collection + "/1", blockRecord("did:plc:a")}, {"at://did:plc:me/" + Collection + "/2", blockRecord("did:plc:b")}}
			out.Cursor = "2"
		} else {
			out.Records = []rec{{"at://did:plc:me/" + Collection + "/3", blockRecord("did:plc:c")}}
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	s := testStore(t, srv.URL)
	ctx := context.Background()
	if err := s.Load(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"did:plc:a", "did:plc:b", "did:plc:c"} {
		if !s.Blocked(ctx, "did:plc:me", d) {
			t.Errorf("%s should be blocked", d)
		}
	}
	if s.Blocked(ctx, "did:plc:me", "did:plc:friend") {
		t.Error("did:plc:friend should not be blocked")
	}
	// Unblocking by record key (as a Jetstream delete event does).
	s.Deleted(ctx, "did:plc:me", "2")
	if s.Blocked(ctx, "did:plc:me", "did:plc:b") {
		t.Error("did:plc:b should be unblocked")
	}
}

func TestLiveEventsAndDuplicateBlocks(t *testing.T) {
	s := testStore(t, "")
	ctx := context.Background()
	// Mark loaded so Blocked doesn't try to load.
	s.rdb.Set(ctx, loadedKey("did:plc:me"), "1", 0)

	s.Created(ctx, "did:plc:me", "x1", blockRecord("did:plc:troll"))
	s.Created(ctx, "did:plc:me", "x2", blockRecord("did:plc:troll"))
	if !s.Blocked(ctx, "did:plc:me", "did:plc:troll") {
		t.Fatal("should be blocked")
	}
	s.Deleted(ctx, "did:plc:me", "x1")
	if !s.Blocked(ctx, "did:plc:me", "did:plc:troll") {
		t.Fatal("still blocked by the second record")
	}
	s.Deleted(ctx, "did:plc:me", "x2")
	if s.Blocked(ctx, "did:plc:me", "did:plc:troll") {
		t.Fatal("should be unblocked")
	}
	s.Created(ctx, "did:plc:me", "x3", json.RawMessage(`{"subject":"not a did"}`))
	if n := s.rdb.HLen(ctx, rkeysKey("did:plc:me")).Val(); n != 0 {
		t.Fatalf("invalid record stored: %d", n)
	}
}

func TestFailedLoadKeepsExistingBlocks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", 500)
	}))
	defer srv.Close()
	s := testStore(t, srv.URL)
	ctx := context.Background()
	s.Created(ctx, "did:plc:me", "x1", blockRecord("did:plc:troll"))
	if err := s.Load(ctx, "did:plc:me"); err == nil {
		t.Fatal("expected an error")
	}
	if !s.Blocked(ctx, "did:plc:me", "did:plc:troll") {
		t.Fatal("a failed load must not drop known blocks")
	}
}
