package pushbatch

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestGapDoublesToACap(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	for i, w := range want {
		if g := Gap(i + 1); g != w {
			t.Errorf("Gap(%d) = %v, want %v", i+1, g, w)
		}
	}
}

type harness struct {
	b       *Batcher
	mr      *miniredis.Miniredis
	waits   []time.Duration
	pending []func()
	flushed []Batch
}

func newHarness(t *testing.T) *harness {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	h := &harness{mr: mr}
	h.b = New(rdb, func(did, key string, b Batch) { h.flushed = append(h.flushed, b) })
	h.b.after = func(d time.Duration, f func()) {
		h.waits = append(h.waits, d)
		h.pending = append(h.pending, f)
	}
	return h
}

func (h *harness) fire() {
	fs := h.pending
	h.pending = nil
	for _, f := range fs {
		f()
	}
}

func TestFirstPushesThenOneUpdateCoversTheRest(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	post := "at://did:plc:me/app.bsky.feed.post/1"

	if !h.b.Offer(ctx, "did:plc:me", post, "like", []byte("alice")) {
		t.Fatal("the first like should push now")
	}
	if h.b.Offer(ctx, "did:plc:me", post, "like", []byte("bob")) {
		t.Fatal("the second like should wait for the update")
	}
	if h.b.Offer(ctx, "did:plc:me", post, "repost", []byte("carol")) {
		t.Fatal("a repost of the same post joins the batch")
	}
	if len(h.pending) != 1 {
		t.Fatalf("%d updates scheduled, want 1", len(h.pending))
	}
	if w := h.waits[0]; w > FirstGap || w < FirstGap-5*time.Second {
		t.Errorf("first update waits %v, want about %v", w, FirstGap)
	}
	h.fire()
	if len(h.flushed) != 1 {
		t.Fatalf("%d updates sent, want 1", len(h.flushed))
	}
	got := h.flushed[0]
	if string(got.Latest) != "carol" || got.Totals["like"] != 2 || got.Totals["repost"] != 1 || got.Total() != 3 {
		t.Errorf("update = %q %v", got.Latest, got.Totals)
	}

	// Nothing new: a second flush says nothing.
	h.b.Flush("did:plc:me", post)
	if len(h.flushed) != 1 {
		t.Error("a flush with nothing pending sent an update")
	}

	// The next one waits the doubled gap.
	if h.b.Offer(ctx, "did:plc:me", post, "like", []byte("dave")) {
		t.Fatal("still batching")
	}
	if w := h.waits[1]; w > Gap(2) || w < Gap(2)-5*time.Second {
		t.Errorf("second update waits %v, want about %v", w, Gap(2))
	}
	h.fire()
	if got := h.flushed[1]; got.Totals["like"] != 3 || string(got.Latest) != "dave" {
		t.Errorf("second update = %q %v", got.Latest, got.Totals)
	}
}

func TestQuietBatchStartsOver(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.b.Offer(ctx, "did:plc:me", "follows", "follow", []byte("a"))
	h.mr.FastForward(Reset + time.Second)
	if !h.b.Offer(ctx, "did:plc:me", "follows", "follow", []byte("b")) {
		t.Error("after a quiet half hour the next one should push now")
	}
}

func TestSubjectsAndAccountsBatchApart(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.b.Offer(ctx, "did:plc:me", "post1", "like", nil)
	if !h.b.Offer(ctx, "did:plc:me", "post2", "like", nil) {
		t.Error("another post's first like should push now")
	}
	if !h.b.Offer(ctx, "did:plc:you", "post1", "like", nil) {
		t.Error("another account's first like should push now")
	}
	if Group("did:plc:me", "post1") == Group("did:plc:me", "post2") || len(Group("did:plc:me", "post1")) != 32 {
		t.Error("groups should differ per subject and be 32 characters")
	}
}

func TestRedisDownPushesNow(t *testing.T) {
	h := newHarness(t)
	h.mr.Close()
	if !h.b.Offer(context.Background(), "did:plc:me", "post1", "like", nil) {
		t.Error("without Redis every one should push")
	}
}
