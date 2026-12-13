package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/counts"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"

	"github.com/grishalr/courier-social/internal/classifier"
)

func TestPushNamesHowManyOthers(t *testing.T) {
	for count, want := range map[int]string{
		0:    "Alice liked your post",
		1:    "Alice liked your post",
		2:    "Alice and 1 other\nliked your post",
		15:   "Alice and 14 others\nliked your post",
		3000: "Alice and 2,999 others\nliked your post",
	} {
		_, body := formatPush(&EnrichedNotification{
			Type: classifier.Like, FromName: "Alice", Collection: "app.bsky.feed.like",
			SubjectURI: "at://did:plc:me/app.bsky.feed.post/1", Count: count,
		})
		if !strings.HasPrefix(body, want) {
			t.Errorf("count %d: %q, want %q", count, body, want)
		}
	}
	// Replies carry their own words: no count.
	if countable(classifier.Reply) || countable(classifier.Quote) || countable(classifier.Follow) {
		t.Error("replies, quotes and follows shouldn't be counted")
	}
}

func TestThousands(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 2999: "2,999", 1234567: "1,234,567"} {
		if got := thousands(n); got != want {
			t.Errorf("%d: %q", n, got)
		}
	}
}

// Only recent posts carry a count; old ones cost no fetch.
func TestCountsOnlyRecentSubjects(t *testing.T) {
	var fetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		w.Write([]byte(`{"total":14}`))
	}))
	defer srv.Close()
	ac := counts.New(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}), svc.New(svc.Config{HTTP: srv.Client()}), srv.URL)
	like := func(subject, rkey string) *EnrichedNotification {
		e := &EnrichedNotification{}
		addCount(context.Background(), ac, &classifier.Notification{
			Type: classifier.Like, Collection: "app.bsky.feed.like", Source: "app.bsky.feed.like:subject.uri",
			URI: "at://did:plc:fan/app.bsky.feed.like/" + rkey, SubjectURI: subject,
		}, e)
		ac.Wait()
		return e
	}
	old := "at://did:plc:me/app.bsky.feed.post/" + tidAt(time.Now().Add(-72*time.Hour))
	like(old, tidAt(time.Now()))
	if e := like(old, tidAt(time.Now())); e.Count != 0 || fetches.Load() != 0 {
		t.Fatalf("old post: count %d, %d fetches", e.Count, fetches.Load())
	}
	recent := "at://did:plc:me/app.bsky.feed.post/" + tidAt(time.Now().Add(-time.Hour))
	like(recent, tidAt(time.Now()))
	if e := like(recent, tidAt(time.Now().Add(time.Second))); e.Count != 15 || fetches.Load() != 1 {
		t.Fatalf("recent post: count %d, %d fetches", e.Count, fetches.Load())
	}
}

func tidAt(t time.Time) string {
	const chars = "234567abcdefghijklmnopqrstuvwxyz"
	v := uint64(t.UnixMicro()) << 10
	b := make([]byte, 13)
	for i := 12; i >= 0; i-- {
		b[i] = chars[v&31]
		v >>= 5
	}
	return string(b)
}
