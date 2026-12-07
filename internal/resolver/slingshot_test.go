package resolver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

const did = "did:plc:abc123"

// fakeNet plays Slingshot, PLC and a PDS on one server, routed by path
// prefix, with any of them switchable to 500s. It records the calls.
type fakeNet struct {
	*httptest.Server
	mu    sync.Mutex
	down  map[string]bool
	calls []string
	// recordFound: the record exists.
	recordFound bool
	// wrongRoute: Slingshot answers every path with a plain 404, as a
	// misconfigured SLINGSHOT_URL does.
	wrongRoute bool
}

func newFakeNet(t *testing.T) *fakeNet {
	f := &fakeNet{down: map[string]bool{}, recordFound: true}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		f.mu.Lock()
		f.calls = append(f.calls, who+" "+rest)
		down := f.down[who]
		found := f.recordFound
		wrongRoute := f.wrongRoute
		f.mu.Unlock()
		if who == "slingshot" && wrongRoute {
			w.WriteHeader(404)
			w.Write([]byte("not found"))
			return
		}
		if down {
			w.WriteHeader(500)
			return
		}
		switch {
		case who == "slingshot" && rest == "xrpc/com.bad-example.identity.resolveMiniDoc":
			json.NewEncoder(w).Encode(map[string]string{"did": did, "handle": "alice.test", "pds": f.URL + "/pds"})
		case rest == "xrpc/com.atproto.repo.getRecord" && !found:
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"RecordNotFound"}`))
		case rest == "xrpc/com.atproto.repo.getRecord":
			json.NewEncoder(w).Encode(map[string]any{"value": map[string]any{"text": "from " + who}})
		case who == "plc":
			json.NewEncoder(w).Encode(map[string]any{"service": []map[string]string{
				{"type": "AtprotoPersonalDataServer", "serviceEndpoint": f.URL + "/pds"},
			}})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeNet) setDown(who string, down bool) { f.mu.Lock(); f.down[who] = down; f.mu.Unlock() }
func (f *fakeNet) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

func newTestResolver(t *testing.T, f *fakeNet) (*Resolver, *svc.Client) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	sc := svc.New(svc.Config{HTTP: f.Client()})
	r := New(rdb, sc)
	r.plcURL = f.URL + "/plc"
	r.SlingshotURL = f.URL + "/slingshot"
	return r, sc
}

func record(r *Resolver) string {
	v := r.fetchRecord(context.Background(), &ATURI{DID: did, Collection: "app.bsky.feed.post", RKey: "1"})
	s, _ := v["text"].(string)
	return s
}

func TestRecordsComeFromSlingshot(t *testing.T) {
	f := newFakeNet(t)
	r, _ := newTestResolver(t, f)
	if got := record(r); got != "from slingshot" {
		t.Fatalf("got %q", got)
	}
	if calls := f.take(); len(calls) != 1 {
		t.Fatalf("calls %v, want Slingshot only", calls)
	}
}

func TestSlingshotDownFallsBackToPLCAndPDS(t *testing.T) {
	f := newFakeNet(t)
	r, _ := newTestResolver(t, f)
	f.setDown("slingshot", true)
	if got := record(r); got != "from pds" {
		t.Fatalf("got %q", got)
	}
	if got := r.resolvePDS(context.Background(), did); got != f.URL+"/pds" {
		t.Fatalf("pds %q", got)
	}
}

// Once Slingshot's breaker opens, it isn't called at all: the PDS is asked
// first, with no wait.
func TestOpenSlingshotIsSkipped(t *testing.T) {
	f := newFakeNet(t)
	r, sc := newTestResolver(t, f)
	f.setDown("slingshot", true)
	for range 5 {
		sc.Get(context.Background(), svc.Slingshot, f.URL+"/slingshot/x")
	}
	f.take()
	if got := record(r); got != "from pds" {
		t.Fatalf("got %q", got)
	}
	for _, c := range f.take() {
		if strings.HasPrefix(c, "slingshot") {
			t.Fatalf("called Slingshot while open: %v", c)
		}
	}
}

// Slingshot reads through to the PDS: its "not found" is final.
func TestNotFoundOnSlingshotIsFinal(t *testing.T) {
	f := newFakeNet(t)
	r, _ := newTestResolver(t, f)
	f.recordFound = false
	if got := record(r); got != "" {
		t.Fatalf("got %q", got)
	}
	if calls := f.take(); len(calls) != 1 {
		t.Fatalf("calls %v, want Slingshot only", calls)
	}
}

// A wrong SLINGSHOT_URL (a plain 404) doesn't stop the PDS being asked.
func TestSlingshot404FallsThrough(t *testing.T) {
	f := newFakeNet(t)
	r, _ := newTestResolver(t, f)
	f.wrongRoute = true
	if got := record(r); got != "from pds" {
		t.Fatalf("got %q", got)
	}
}

func TestHandleFromSlingshotThenCached(t *testing.T) {
	f := newFakeNet(t)
	r, _ := newTestResolver(t, f)
	if h := r.resolveHandle(context.Background(), did); h != "alice.test" {
		t.Fatalf("handle %q", h)
	}
	f.take()
	f.setDown("slingshot", true)
	if h := r.resolveHandle(context.Background(), did); h != "alice.test" {
		t.Fatalf("cached handle %q", h)
	}
	if calls := f.take(); len(calls) != 0 {
		t.Fatalf("calls %v, want none", calls)
	}
	// The identity lookup also learned the PDS.
	if got := r.resolvePDS(context.Background(), did); got != f.URL+"/pds" {
		t.Fatalf("pds %q", got)
	}
}

func TestNoSlingshotConfigured(t *testing.T) {
	f := newFakeNet(t)
	r, _ := newTestResolver(t, f)
	r.SlingshotURL = ""
	if got := record(r); got != "from pds" {
		t.Fatalf("got %q", got)
	}
}

// The text fetch says when a record couldn't be fetched, and doesn't when
// it's gone: only the first is worth trying again.
func TestFetchRecordTextErrTellsFailureFromGone(t *testing.T) {
	f := newFakeNet(t)
	r, _ := newTestResolver(t, f)
	uri := "at://" + did + "/app.bsky.feed.post/1"
	if text, err := r.FetchRecordTextErr(context.Background(), uri); err != nil || text == "" {
		t.Fatalf("up: %q, %v", text, err)
	}
	f.mu.Lock()
	f.recordFound = false
	f.mu.Unlock()
	if text, err := r.FetchRecordTextErr(context.Background(), uri); err != nil || text != "" {
		t.Fatalf("gone: %q, %v; want no text and no error", text, err)
	}
	f.setDown("slingshot", true)
	f.setDown("pds", true)
	if _, err := r.FetchRecordTextErr(context.Background(), uri); err == nil {
		t.Fatal("both down: no error")
	}
}
