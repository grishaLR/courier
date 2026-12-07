package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/hydrator"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// A service that hangs can't hold a push past the enrichment budget: the
// notification goes out without what it would have added.
func TestEnrichmentIsBoundedBySlowServices(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	services := svc.New(svc.Config{HTTP: slow.Client(), Timeout: 10 * time.Second})
	hyd := hydrator.New(rdb, slow.URL, services)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	e := enrichNotification(ctx, &classifier.Notification{
		Type: classifier.Like, FromDID: "did:plc:them", ForDID: "did:plc:me",
		Collection: "app.bsky.feed.like", URI: "at://did:plc:them/app.bsky.feed.like/1",
	}, nil, hyd, nil, nil, nil)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("enrichment took %s, want it cut off at the budget", took)
	}
	if e == nil || e.FromName != "" || e.URI == "" {
		t.Fatalf("got %+v, want the notification without a profile", e)
	}
	// The caller running out of time isn't the service's fault.
	h := services.Health()
	if len(h) != 1 || h[0].Name != svc.AppView {
		t.Fatalf("health %+v, want the AppView's", h)
	}
	if h[0].Failures != 0 {
		t.Fatalf("health %+v: a short budget cut-off counted as a failure", h)
	}
}

func TestClientIPKey(t *testing.T) {
	r := httptest.NewRequest("GET", "/status", nil)
	r.RemoteAddr = "10.0.0.1:1234"
	r.Header.Set("Fly-Client-IP", "203.0.113.9")
	r.Header.Set("X-Real-IP", "198.51.100.1")
	if k, _ := clientIPKey(r); k != "10.0.0.1" {
		t.Fatalf("off Fly: %q", k)
	}
	t.Setenv("FLY_APP_NAME", "courier")
	if k, _ := clientIPKey(r); k != "203.0.113.9" {
		t.Fatalf("on Fly: %q", k)
	}
}

func TestPublicStatusCORS(t *testing.T) {
	h := publicStatusCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests) // as the rate limit answers
	}))
	for path, want := range map[string]string{"/status": "*", "/register": ""} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}
