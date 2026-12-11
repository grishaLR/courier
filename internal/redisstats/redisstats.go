// Package redisstats counts the Redis commands a process sends, by command
// and key prefix (the key up to its first colon), and logs the totals now
// and then. It's for finding what drives a per-command bill: switched on
// with REDIS_COUNT_COMMANDS, off by default. Messages arriving on a
// subscription (pub/sub) don't pass through hooks and aren't counted.
package redisstats

import (
	"context"
	"fmt"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Counter is a go-redis hook. Add it with rdb.AddHook, then Run it.
type Counter struct {
	mu     sync.Mutex
	counts map[string]int64
}

func New() *Counter { return &Counter{counts: map[string]int64{}} }

func (c *Counter) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return next(ctx, network, addr)
	}
}

func (c *Counter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		c.add(cmd)
		return next(ctx, cmd)
	}
}

// ProcessPipelineHook counts each command in a pipeline: the provider
// bills them one by one.
func (c *Counter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			c.add(cmd)
		}
		return next(ctx, cmds)
	}
}

func (c *Counter) add(cmd redis.Cmder) {
	k := Label(cmd.Args())
	c.mu.Lock()
	c.counts[k]++
	c.mu.Unlock()
}

// Label is "<command> <key prefix>": "get session", "evalsha devices".
// For EVAL and EVALSHA the prefix is the script's first key's.
func Label(args []any) string {
	if len(args) == 0 {
		return "?"
	}
	name := strings.ToLower(fmt.Sprint(args[0]))
	key := -1
	switch name {
	case "eval", "evalsha", "eval_ro", "evalsha_ro":
		if len(args) > 3 {
			if n, err := strconv.Atoi(fmt.Sprint(args[2])); err == nil && n > 0 {
				key = 3
			}
		}
	case "ping", "hello", "client", "multi", "exec", "info", "auth", "select", "scan":
	default:
		if len(args) > 1 {
			key = 1
		}
	}
	if key < 0 {
		return name
	}
	prefix := fmt.Sprint(args[key])
	if i := strings.IndexByte(prefix, ':'); i >= 0 {
		prefix = prefix[:i]
	}
	return name + " " + prefix
}

// Take returns the counts so far and starts over.
func (c *Counter) Take() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.counts
	c.counts = map[string]int64{}
	return out
}

// Run logs the counts every interval, the largest first, until ctx is done.
func (c *Counter) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if line := Summary(c.Take(), 30); line != "" {
				log.Printf("redis commands, last %s: %s", every, line)
			}
		}
	}
}

// Summary is the total, then the top labels: "1234 total; get session 300, ...".
func Summary(counts map[string]int64, top int) string {
	if len(counts) == 0 {
		return ""
	}
	type kv struct {
		k string
		n int64
	}
	var all []kv
	var total int64
	for k, n := range counts {
		all = append(all, kv{k, n})
		total += n
	}
	sort.Slice(all, func(i, j int) bool { return all[i].n > all[j].n || (all[i].n == all[j].n && all[i].k < all[j].k) })
	if len(all) > top {
		all = all[:top]
	}
	parts := make([]string, len(all))
	for i, e := range all {
		parts[i] = fmt.Sprintf("%s %d", e.k, e.n)
	}
	return fmt.Sprintf("%d total; %s", total, strings.Join(parts, ", "))
}
