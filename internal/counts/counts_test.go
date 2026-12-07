package counts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

const post = "at://did:plc:me/app.bsky.feed.post/1"
const likes = "app.bsky.feed.like:subject.uri"

func setup(t *testing.T, handler http.HandlerFunc) (*Counter, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := New(redis.NewClient(&redis.Options{Addr: mr.Addr()}), svc.New(svc.Config{HTTP: srv.Client()}), srv.URL)
	return c, mr
}

func TestNoteCountsFromTheRefreshedTotal(t *testing.T) {
	var calls atomic.Int32
	c, mr := setup(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/xrpc/blue.microcosm.links.getBacklinksCount" ||
			r.URL.Query().Get("subject") != post || r.URL.Query().Get("source") != likes {
			t.Errorf("unexpected request %s", r.URL)
		}
		w.Write([]byte(`{"total":14}`))
	})
	ctx := context.Background()

	// Nothing cached: no count, and nothing fetched on the push's path.
	if _, ok := c.Note(ctx, post, likes, "at://alice/like/1", time.Time{}); ok {
		t.Fatal("count before any refresh")
	}
	if calls.Load() != 0 {
		t.Fatal("Note called Constellation")
	}

	c.Refresh(post, likes)
	c.Wait()
	if n, ok := c.Note(ctx, post, likes, "at://bob/like/1", time.Time{}); !ok || n != 15 {
		t.Fatalf("got %d, %v; want 15", n, ok)
	}
	// The same action seen again (another machine, another path) isn't
	// counted twice.
	if n, _ := c.Note(ctx, post, likes, "at://bob/like/1", time.Time{}); n != 15 {
		t.Fatalf("repeat counted: %d", n)
	}
	if n, _ := c.Note(ctx, post, likes, "at://carol/like/1", time.Time{}); n != 16 {
		t.Fatalf("got %d, want 16", n)
	}

	// Refreshes of one record are at most once per RefreshEvery.
	c.Refresh(post, likes)
	c.Wait()
	if calls.Load() != 1 {
		t.Fatalf("%d fetches within a minute", calls.Load())
	}
	mr.FastForward(time.Minute + time.Second)
	c.Refresh(post, likes)
	c.Wait()
	if calls.Load() != 2 {
		t.Fatalf("%d fetches; want a second after a minute", calls.Load())
	}
	// The refreshed total replaces the running count and forgets which
	// actions were seen.
	if n, _ := c.Note(ctx, post, likes, "at://bob/like/1", time.Time{}); n != 15 {
		t.Fatalf("after refresh got %d, want 15", n)
	}
}

func TestRefreshFailureCachesNothing(t *testing.T) {
	c, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	})
	c.Refresh(post, likes)
	c.Wait()
	if _, ok := c.Note(context.Background(), post, likes, "at://alice/like/1", time.Time{}); ok {
		t.Fatal("a failed refresh left a count")
	}
}

func TestOffOrNil(t *testing.T) {
	var nilCounter *Counter
	nilCounter.Refresh(post, likes)
	if _, ok := nilCounter.Note(context.Background(), post, likes, "x", time.Time{}); ok {
		t.Fatal("nil counter counted")
	}
}

func TestSource(t *testing.T) {
	for _, tc := range []struct {
		collection, record, subject, want string
	}{
		{"app.bsky.feed.like", `{"subject":{"uri":"` + post + `","cid":"bafy"},"createdAt":"x"}`, post, "app.bsky.feed.like:subject.uri"},
		{"social.grain.favorite", `{"subject":"` + post + `","createdAt":"x"}`, post, "social.grain.favorite:subject"},
		// A reply names the post as parent and root: parent is the one.
		{"app.bsky.feed.post", `{"text":"hi","reply":{"root":{"uri":"` + post + `"},"parent":{"uri":"` + post + `"}}}`, post, "app.bsky.feed.post:reply.parent.uri"},
		{"app.bsky.feed.like", `{"subject":{"uri":"at://someone/else"}}`, post, ""},
		{"app.bsky.feed.like", `not json`, post, ""},
		{"app.bsky.feed.like", ``, post, ""},
	} {
		if got := Source(tc.collection, json.RawMessage(tc.record), tc.subject); got != tc.want {
			t.Errorf("%s %s: got %q, want %q", tc.collection, tc.record, got, tc.want)
		}
	}
}

// tid makes a TID record key for t.
func tid(t time.Time) string {
	v := uint64(t.UnixMicro()) << 10
	b := make([]byte, 13)
	for i := 12; i >= 0; i-- {
		b[i] = tidChars[v&31]
		v >>= 5
	}
	return string(b)
}

func TestActionsMadeBeforeTheRefreshArentAddedAgain(t *testing.T) {
	c, _ := setup(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"total":14}`))
	})
	ctx := context.Background()
	c.Refresh(post, likes)
	c.Wait()

	// A replay delivering a like from before the refresh: Constellation
	// already counted it.
	if n, _ := c.Note(ctx, post, likes, "at://alice/like/old", time.Now().Add(-10*time.Minute)); n != 14 {
		t.Fatalf("late delivery counted: %d, want 14", n)
	}
	// One made during Constellation's indexing lag may not be counted yet.
	if n, _ := c.Note(ctx, post, likes, "at://bob/like/lag", time.Now().Add(-2*time.Second)); n != 15 {
		t.Fatalf("got %d, want 15", n)
	}
	if n, _ := c.Note(ctx, post, likes, "at://carol/like/new", time.Now()); n != 16 {
		t.Fatalf("got %d, want 16", n)
	}
}

func TestMade(t *testing.T) {
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	if got := Made("at://did:plc:a/app.bsky.feed.like/"+tid(at), nil); !got.Equal(at) {
		t.Errorf("from TID: %v", got)
	}
	if got := Made("at://did:plc:a/x.y.z/self", json.RawMessage(`{"createdAt":"2026-12-07T12:00:00Z"}`)); !got.Equal(at) {
		t.Errorf("from createdAt: %v", got)
	}
	if got := Made("at://did:plc:a/x.y.z/self", nil); !got.IsZero() {
		t.Errorf("nothing to go on: %v", got)
	}
	// Real Bluesky keys decode to plausible times.
	if got, ok := TIDTime("3n43jaxvwls2e"); !ok || got.Year() != 2026 {
		t.Errorf("real TID: %v %v", got, ok)
	}
	for _, bad := range []string{"self", "3n43jaxvwls2", "3n43jaxvwls2!", "zzzzzzzzzzzzz"} {
		if _, ok := TIDTime(bad); ok {
			t.Errorf("%q accepted as a TID", bad)
		}
	}
}
