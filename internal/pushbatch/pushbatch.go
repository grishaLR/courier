// Package pushbatch turns a run of likes, reposts or follows into one push
// that keeps updating, instead of one push each.
//
// The first one pushes right away. Later ones on the same subject wait for
// a gap since the last push, and that gap doubles each time (30s, 1m, 2m,
// 4m, 8m, then 15m at most): one push then covers all of them, replacing
// the earlier push on the phone. After 30 minutes with nothing new the
// batch is forgotten, and the next one pushes right away again.
package pushbatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// FirstGap is the wait after the first push; each later gap doubles.
	FirstGap = 30 * time.Second
	// MaxGap is the longest gap between two pushes about one subject.
	MaxGap = 15 * time.Minute
	// Reset is how long a batch lasts with nothing new.
	Reset = 30 * time.Minute
)

// Gap is the wait after the step'th push (counted from 1).
func Gap(step int) time.Duration {
	g := FirstGap
	for i := 1; i < step && g < MaxGap; i++ {
		g *= 2
	}
	return min(g, MaxGap)
}

// Batch is what an update push says: the latest one in, as the caller
// stored it, and how many of each kind the batch has had, the first
// included.
type Batch struct {
	Latest []byte
	Totals map[string]int
}

// Total is how many of every kind the batch has had.
func (b Batch) Total() int {
	n := 0
	for _, c := range b.Totals {
		n += c
	}
	return n
}

type Batcher struct {
	rdb   *redis.Client
	flush func(did, key string, b Batch)
	first time.Duration
	max   time.Duration
	reset time.Duration
}

// New returns a batcher that calls flush (once per update, from any one
// machine) when an update push is due. Run must be running on some machine
// for updates to go out.
func New(rdb *redis.Client, flush func(did, key string, b Batch)) *Batcher {
	return &Batcher{rdb: rdb, flush: flush, first: FirstGap, max: MaxGap, reset: Reset}
}

func hash(did, key string) string {
	sum := sha256.Sum256([]byte(did + "|" + key))
	return hex.EncodeToString(sum[:16])
}

// Group is the push group for a batch: later pushes replace earlier ones
// on the phone. 32 characters of [0-9a-f].
func Group(did, key string) string { return hash(did, "batch|"+key) }

func batchKey(did, key string) string { return "push_batch:" + did + ":" + hash(did, key) }

// dueKey is a sorted set of batches with an update waiting, scored by when
// it's due, so an update survives the machine that scheduled it.
const dueKey = "push_batch_due"

func member(did, key string) string { return did + "\n" + key }

// offerScript records one notification in a batch. It returns 1 when it
// starts the batch (push it now), else 0, having made sure an update is
// due: the step'th gap after the last push.
var offerScript = redis.NewScript(`
local created = redis.call('HSETNX', KEYS[1], 'step', 1)
redis.call('HINCRBY', KEYS[1], 'n:' .. ARGV[2], 1)
redis.call('HSET', KEYS[1], 'latest', ARGV[3])
redis.call('PEXPIRE', KEYS[1], ARGV[4])
if created == 1 then
  redis.call('HSET', KEYS[1], 'last', ARGV[1])
  return 1
end
redis.call('HINCRBY', KEYS[1], 'pending', 1)
local step = tonumber(redis.call('HGET', KEYS[1], 'step'))
local last = tonumber(redis.call('HGET', KEYS[1], 'last') or ARGV[1])
local gap = tonumber(ARGV[5]) * 2 ^ (step - 1)
if gap > tonumber(ARGV[6]) then gap = tonumber(ARGV[6]) end
redis.call('ZADD', KEYS[2], 'NX', last + gap, ARGV[7])
return 0
`)

// flushScript claims a due update (one machine wins) and takes what's
// pending for it, starting the next gap. It returns nothing when another
// machine claimed it or there's nothing to say.
var flushScript = redis.NewScript(`
if redis.call('ZREM', KEYS[2], ARGV[3]) == 0 then return false end
local p = tonumber(redis.call('HGET', KEYS[1], 'pending') or '0')
if p == 0 then return false end
redis.call('HSET', KEYS[1], 'pending', 0, 'last', ARGV[1])
redis.call('HINCRBY', KEYS[1], 'step', 1)
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return redis.call('HGETALL', KEYS[1])
`)

// Offer adds one notification of kind to the batch for key (what it's
// about: a post, or "follows"). latest is what an update push would say
// if this were the last one in. It reports whether to push this one now;
// if not, an update push will cover it. Errors push now: a push too many
// beats a lost one.
func (b *Batcher) Offer(ctx context.Context, did, key, kind string, latest []byte) bool {
	first, err := offerScript.Run(ctx, b.rdb, []string{batchKey(did, key), dueKey},
		time.Now().UnixMilli(), kind, latest, b.reset.Milliseconds(),
		b.first.Milliseconds(), b.max.Milliseconds(), member(did, key)).Int()
	return err != nil || first == 1
}

// Run sends updates as they come due, checking every interval, until ctx
// ends. Every machine can run it: each update goes out from one.
func (b *Batcher) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			b.FlushDue(ctx)
		}
	}
}

// FlushDue sends every update that's due now.
func (b *Batcher) FlushDue(ctx context.Context) {
	due, err := b.rdb.ZRangeByScore(ctx, dueKey, &redis.ZRangeBy{
		Min: "-inf", Max: strconv.FormatInt(time.Now().UnixMilli(), 10), Count: 200,
	}).Result()
	if err != nil {
		return
	}
	for _, m := range due {
		did, key, ok := strings.Cut(m, "\n")
		if !ok {
			b.rdb.ZRem(ctx, dueKey, m)
			continue
		}
		b.Flush(did, key)
	}
}

// Flush sends the update for key's batch now, if one is due and anything
// is pending.
func (b *Batcher) Flush(did, key string) {
	ctx := context.Background()
	res, err := flushScript.Run(ctx, b.rdb, []string{batchKey(did, key), dueKey},
		time.Now().UnixMilli(), b.reset.Milliseconds(), member(did, key)).StringSlice()
	if err != nil || len(res) == 0 {
		return
	}
	batch := Batch{Totals: map[string]int{}}
	for i := 0; i+1 < len(res); i += 2 {
		field, val := res[i], res[i+1]
		switch {
		case field == "latest":
			batch.Latest = []byte(val)
		case strings.HasPrefix(field, "n:"):
			n, _ := strconv.Atoi(val)
			batch.Totals[field[2:]] = n
		}
	}
	b.flush(did, key, batch)
}
