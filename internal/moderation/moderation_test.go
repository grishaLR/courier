package moderation

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

func setup(t *testing.T, handler http.HandlerFunc) *Moderator {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	m := New(rdb, svc.New(svc.Config{HTTP: srv.Client()}))
	m.labelerURL = srv.URL
	return m
}

func TestLabeledActorIsBlocked(t *testing.T) {
	m := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"labels":[{"val":"spam"}]}`))
	})
	if m.Check(context.Background(), "did:plc:spammer") {
		t.Fatal("labeled actor allowed")
	}
}

// When the labeler can't be reached, let the notification through but don't
// remember that: the next check asks again.
func TestLabelerOutageFailsOpenWithoutCaching(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	m := setup(t, func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"labels":[{"val":"spam"}]}`))
	})
	ctx := context.Background()
	if !m.Check(ctx, "did:plc:spammer") {
		t.Fatal("outage should fail open")
	}
	down.Store(false)
	if m.Check(ctx, "did:plc:spammer") {
		t.Fatal("the outage's answer was cached: labeled actor allowed after recovery")
	}
}
