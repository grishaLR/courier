package redisstats

import (
	"context"
	"os"
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestLabel(t *testing.T) {
	cases := []struct {
		args []any
		want string
	}{
		{[]any{"GET", "session:abc"}, "get session"},
		{[]any{"hget", "devices:did:plc:x", "id"}, "hget devices"},
		{[]any{"exists", "watched_dids"}, "exists watched_dids"},
		{[]any{"evalsha", "deadbeef", "2", "devices:did:plc:x", "token:t", "arg"}, "evalsha devices"},
		{[]any{"evalsha", "deadbeef", "0", "arg"}, "evalsha"},
		{[]any{"ping"}, "ping"},
		{[]any{"exec"}, "exec"},
		{nil, "?"},
	}
	for _, c := range cases {
		if got := Label(c.args); got != c.want {
			t.Errorf("Label(%v) = %q, want %q", c.args, got, c.want)
		}
	}
}

func TestSummary(t *testing.T) {
	got := Summary(map[string]int64{"get session": 5, "hget devices": 9, "ping": 1}, 2)
	if want := "15 total; hget devices 9, get session 5"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if Summary(nil, 5) != "" {
		t.Fatal("no counts: no line")
	}
}

// Needs a disposable Redis: REDIS_TEST_ADDR=localhost:6399 go test ./internal/redisstats
func TestCountsCommandsAndPipelines(t *testing.T) {
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("REDIS_TEST_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	defer rdb.Close()
	c := New()
	rdb.AddHook(c)
	ctx := context.Background()
	// The first command also opens a connection, whose setup (hello,
	// client) is counted too: only the labels below are checked.
	rdb.Get(ctx, "session:x")
	pipe := rdb.Pipeline()
	pipe.Get(ctx, "session:y")
	pipe.Exists(ctx, "blocks_known:z")
	pipe.Exec(ctx)
	got := c.Take()
	if got["get session"] != 2 || got["exists blocks_known"] != 1 {
		t.Fatalf("counts = %v", got)
	}
}
