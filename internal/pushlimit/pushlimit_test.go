package pushlimit

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Needs a disposable Redis: REDIS_TEST_ADDR=localhost:6399 go test ./internal/pushlimit
func TestBurstIsCappedAndSummarized(t *testing.T) {
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("REDIS_TEST_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { rdb.FlushDB(context.Background()); rdb.Close() })

	var mu sync.Mutex
	summaries := map[string]int{}
	done := make(chan struct{}, 2)
	l := New(rdb, func(did string, held int) {
		mu.Lock()
		summaries[did] += held
		mu.Unlock()
		done <- struct{}{}
	})
	l.delay = 50 * time.Millisecond

	// Avoid a minute boundary splitting the burst.
	if s := time.Now().Second(); s > 57 {
		time.Sleep(time.Duration(61-s) * time.Second)
	}
	ctx := context.Background()
	allowed := 0
	for i := 0; i < PerMinute+5; i++ {
		if l.Allow(ctx, "did:plc:viral") {
			allowed++
		}
	}
	if allowed != PerMinute {
		t.Fatalf("allowed %d, want %d", allowed, PerMinute)
	}
	if !l.Allow(ctx, "did:plc:quiet") {
		t.Fatal("another account was limited")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("no summary")
	}
	mu.Lock()
	defer mu.Unlock()
	if summaries["did:plc:viral"] != 5 || len(summaries) != 1 {
		t.Fatalf("summaries = %v", summaries)
	}
}
