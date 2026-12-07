package hydrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

const did = "did:plc:abc123"

var takenDown atomic.Bool

func setup(t *testing.T) (*Hydrator, *miniredis.Miniredis, *atomic.Bool) {
	appviewDown := &atomic.Bool{}
	takenDown.Store(false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/appview/"):
			if appviewDown.Load() {
				w.WriteHeader(502)
				return
			}
			if takenDown.Load() {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":"AccountTakedown","message":"Account has been suspended"}`))
				return
			}
			w.Write([]byte(`{"handle":"alice.test","displayName":"Alice (appview)","avatar":"https://cdn.bsky.app/img/avatar/x"}`))
		case strings.HasSuffix(r.URL.Path, "resolveMiniDoc"):
			w.Write([]byte(`{"did":"` + did + `","handle":"alice.test","pds":"https://pds.test"}`))
		case strings.HasSuffix(r.URL.Path, "getRecord"):
			w.Write([]byte(`{"value":{"displayName":"Alice","avatar":{"$type":"blob","ref":{"$link":"bafkcid"}}}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	mr := miniredis.RunT(t)
	h := New(redis.NewClient(&redis.Options{Addr: mr.Addr()}), srv.URL+"/appview", svc.New(svc.Config{HTTP: srv.Client()}))
	h.SlingshotURL = srv.URL + "/slingshot"
	return h, mr, appviewDown
}

func TestProfileFromBlueskyFirst(t *testing.T) {
	h, mr, _ := setup(t)
	p, err := h.GetProfile(context.Background(), did)
	if err != nil || p.DisplayName != "Alice (appview)" {
		t.Fatalf("got %+v, %v", p, err)
	}
	if ttl := mr.TTL(cacheKey(did)); ttl != profileTTL {
		t.Fatalf("ttl %v", ttl)
	}
}

func TestProfileFallsBackToSlingshot(t *testing.T) {
	h, mr, down := setup(t)
	down.Store(true)
	p, err := h.GetProfile(context.Background(), did)
	if err != nil {
		t.Fatal(err)
	}
	want := ActorProfile{DisplayName: "Alice", Handle: "alice.test", Avatar: "https://cdn.bsky.app/img/avatar/plain/" + did + "/bafkcid@jpeg"}
	if *p != want {
		t.Fatalf("got %+v", p)
	}
	// Kept briefly, so Bluesky's answer replaces it once it's back.
	if ttl := mr.TTL(cacheKey(did)); ttl != fallbackProfileTTL {
		t.Fatalf("ttl %v", ttl)
	}
	mr.FastForward(fallbackProfileTTL + time.Second)
	down.Store(false)
	if p, _ := h.GetProfile(context.Background(), did); p.DisplayName != "Alice (appview)" {
		t.Fatalf("after recovery %+v", p)
	}
}

// The API answering "taken down" is an answer: no profile is rebuilt from
// the account's own records.
func TestTakenDownAccountGetsNoFallback(t *testing.T) {
	h, mr, _ := setup(t)
	takenDown.Store(true)
	if p, err := h.GetProfile(context.Background(), did); err == nil {
		t.Fatalf("got %+v", p)
	}
	if mr.Exists(cacheKey(did)) {
		t.Fatal("cached a profile")
	}
}

func TestBothDownIsAnError(t *testing.T) {
	h, _, down := setup(t)
	down.Store(true)
	h.SlingshotURL = ""
	if _, err := h.GetProfile(context.Background(), did); err == nil {
		t.Fatal("no error")
	}
}
