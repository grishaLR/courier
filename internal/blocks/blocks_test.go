package blocks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// Needs a disposable Redis: REDIS_TEST_ADDR=localhost:6399 go test ./internal/blocks
func testStore(t *testing.T, pds string) *Store {
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("REDIS_TEST_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	s := New(rdb, func(context.Context, string) string { return pds }, http.DefaultClient)
	// Background loads finish before the database is emptied, so none
	// leaks into the next test.
	t.Cleanup(func() { s.Wait(); rdb.FlushDB(context.Background()); rdb.Close() })
	return s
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

// fakeConstellation answers getBacklinks for blocks: blocked lists the
// "user→actor" pairs that have a block record. down makes it fail.
func fakeConstellation(t *testing.T, blocked map[string]bool, down bool, calls *int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		q := r.URL.Query()
		if r.URL.Path != "/xrpc/blue.microcosm.links.getBacklinks" || q.Get("source") != Collection+":subject" {
			t.Errorf("unexpected request %s", r.URL)
		}
		if down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		if blocked[q.Get("did")+"→"+q.Get("subject")] {
			json.NewEncoder(w).Encode(map[string]any{"total": 1, "records": []any{
				map[string]string{"did": q.Get("did"), "collection": Collection, "rkey": "cxrkey"},
			}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"total": 0, "records": []any{}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func downPDS(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestConstellationCoversAListThatNeverLoaded(t *testing.T) {
	s := testStore(t, downPDS(t))
	calls := 0
	cx := fakeConstellation(t, map[string]bool{"did:plc:me→did:plc:troll": true}, false, &calls)
	s.UseConstellation(svc.New(svc.Config{HTTP: cx.Client()}), cx.URL)
	ctx := context.Background()

	if !s.Blocked(ctx, "did:plc:me", "did:plc:troll") {
		t.Fatal("block missed while the PDS is down")
	}
	if s.Blocked(ctx, "did:plc:me", "did:plc:friend") {
		t.Fatal("friend blocked")
	}
	// Answers are cached.
	before := calls
	s.Blocked(ctx, "did:plc:me", "did:plc:troll")
	s.Blocked(ctx, "did:plc:me", "did:plc:friend")
	if calls != before {
		t.Fatalf("asked Constellation again: %d → %d", before, calls)
	}
}

func TestBothDownLetsItThrough(t *testing.T) {
	s := testStore(t, downPDS(t))
	calls := 0
	cx := fakeConstellation(t, nil, true, &calls)
	s.UseConstellation(svc.New(svc.Config{HTTP: cx.Client()}), cx.URL)
	if s.Blocked(context.Background(), "did:plc:me", "did:plc:someone") {
		t.Fatal("blocked with nothing to go on")
	}
	if calls == 0 {
		t.Fatal("Constellation wasn't asked")
	}
}

func TestLoadedListIsTrustedWithoutConstellation(t *testing.T) {
	pds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"records": []any{}})
	}))
	t.Cleanup(pds.Close)
	s := testStore(t, pds.URL)
	calls := 0
	cx := fakeConstellation(t, map[string]bool{"did:plc:me→did:plc:x": true}, false, &calls)
	s.UseConstellation(svc.New(svc.Config{HTTP: cx.Client()}), cx.URL)
	ctx := context.Background()
	if err := s.Load(ctx, "did:plc:me"); err != nil {
		t.Fatal(err)
	}
	if s.Blocked(ctx, "did:plc:me", "did:plc:x") || calls != 0 {
		t.Fatalf("a loaded list consulted Constellation (%d calls)", calls)
	}
	// A reload in flight, or failing, still trusts the list once it has
	// loaded.
	s.rdb.Set(ctx, loadedKey("did:plc:me"), "loading", 0)
	if s.Blocked(ctx, "did:plc:me", "did:plc:x") || calls != 0 {
		t.Fatalf("reload consulted Constellation (%d calls)", calls)
	}
}

// A block found through Constellation goes into the list, so an unblock
// from Jetstream takes effect at once.
func TestConstellationBlockIsUndoneByAnUnblock(t *testing.T) {
	s := testStore(t, downPDS(t))
	calls := 0
	cx := fakeConstellation(t, map[string]bool{"did:plc:me→did:plc:troll": true}, false, &calls)
	s.UseConstellation(svc.New(svc.Config{HTTP: cx.Client()}), cx.URL)
	ctx := context.Background()
	if !s.Blocked(ctx, "did:plc:me", "did:plc:troll") {
		t.Fatal("block missed")
	}
	s.Deleted(ctx, "did:plc:me", "cxrkey")
	cx.Close() // asking again would now fail, and so let it through anyway
	if s.Blocked(ctx, "did:plc:me", "did:plc:troll") {
		t.Fatal("unblock didn't take effect")
	}
}

func TestLoadReportsAnotherLoadRunning(t *testing.T) {
	s := testStore(t, "http://unused")
	ctx := context.Background()
	s.rdb.Set(ctx, loadedKey("did:plc:me"), "loading", time.Minute)
	if err := s.Load(ctx, "did:plc:me"); !errors.Is(err, ErrLoading) {
		t.Fatalf("got %v, want ErrLoading", err)
	}
}

// A list loaded before blocks_known existed is marked known while it's
// fresh, so a failing reload later doesn't fall back to Constellation.
func TestFreshListFromBeforeIsMarkedKnown(t *testing.T) {
	s := testStore(t, downPDS(t))
	calls := 0
	cx := fakeConstellation(t, nil, false, &calls)
	s.UseConstellation(svc.New(svc.Config{HTTP: cx.Client()}), cx.URL)
	ctx := context.Background()
	s.rdb.Set(ctx, loadedKey("did:plc:me"), "1", time.Hour)
	s.Blocked(ctx, "did:plc:me", "did:plc:a")
	s.rdb.Del(ctx, loadedKey("did:plc:me")) // expired; the reload will fail
	s.Blocked(ctx, "did:plc:me", "did:plc:b")
	if calls != 0 {
		t.Fatalf("asked Constellation %d times about a list that had loaded", calls)
	}
}
