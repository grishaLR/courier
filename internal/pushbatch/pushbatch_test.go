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
	rdb     *redis.Client
	flushed []Batch
}

func newHarness(t *testing.T) *harness {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })
	h := &harness{mr: mr, rdb: rdb}
	h.b = New(rdb, func(did, key string, b Batch) { h.flushed = append(h.flushed, b) })
	return h
}

// dueIn is how long until the batch's update is due, or -1 if none is.
func (h *harness) dueIn(t *testing.T, did, key string) time.Duration {
	score, err := h.rdb.ZScore(context.Background(), dueKey, member(did, key)).Result()
	if err != nil {
		return -1
	}
	return time.Until(time.UnixMilli(int64(score)))
}

func near(got, want time.Duration) bool { return got <= want && got > want-5*time.Second }

func TestFirstPushesThenOneUpdateCoversTheRest(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	me, post := "did:plc:me", "at://did:plc:me/app.bsky.feed.post/1"

	if !h.b.Offer(ctx, me, post, "like", []byte("alice")) {
		t.Fatal("the first like should push now")
	}
	if h.dueIn(t, me, post) != -1 {
		t.Fatal("nothing waits after the first push")
	}
	if h.b.Offer(ctx, me, post, "like", []byte("bob")) {
		t.Fatal("the second like should wait for the update")
	}
	if h.b.Offer(ctx, me, post, "repost", []byte("carol")) {
		t.Fatal("a repost of the same post joins the batch")
	}
	if d := h.dueIn(t, me, post); !near(d, FirstGap) {
		t.Fatalf("first update due in %v, want about %v", d, FirstGap)
	}

	// Not due yet: nothing goes out.
	h.b.FlushDue(ctx)
	if len(h.flushed) != 0 {
		t.Fatal("an update went out before it was due")
	}

	// Due, from whichever machine looks first (the schedule is in Redis,
	// so a restart in between loses nothing).
	h.rdb.ZAdd(ctx, dueKey, redis.Z{Score: 0, Member: member(me, post)})
	h.b.FlushDue(ctx)
	h.b.FlushDue(ctx) // a second machine finds nothing left
	if len(h.flushed) != 1 {
		t.Fatalf("%d updates sent, want 1", len(h.flushed))
	}
	got := h.flushed[0]
	if string(got.Latest) != "carol" || got.Totals["like"] != 2 || got.Totals["repost"] != 1 || got.Total() != 3 {
		t.Errorf("update = %q %v", got.Latest, got.Totals)
	}

	// The next one waits the doubled gap.
	if h.b.Offer(ctx, me, post, "like", []byte("dave")) {
		t.Fatal("still batching")
	}
	if d := h.dueIn(t, me, post); !near(d, Gap(2)) {
		t.Errorf("second update due in %v, want about %v", d, Gap(2))
	}
	h.b.Flush(me, post)
	if got := h.flushed[1]; got.Totals["like"] != 3 || string(got.Latest) != "dave" {
		t.Errorf("second update = %q %v", got.Latest, got.Totals)
	}
}

func TestGapInRedisMatchesGap(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for step := 1; step <= 7; step++ {
		h.b.Offer(ctx, "did:plc:me", "p", "like", nil) // first, or pending
		if step == 1 {
			h.b.Offer(ctx, "did:plc:me", "p", "like", nil)
		}
		if d := h.dueIn(t, "did:plc:me", "p"); !near(d, Gap(step)) {
			t.Errorf("step %d due in %v, want about %v", step, d, Gap(step))
		}
		h.b.Flush("did:plc:me", "p")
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
