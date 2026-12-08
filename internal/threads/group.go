package threads

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// Window is how long replies in one thread are gathered into one push and
// one inbox row, counted from the first.
const Window = 10 * time.Minute

// grace keeps a window's count readable after it closes, for its summary.
const grace = 5 * time.Minute

// Burst says what to do with one reply in a followed thread.
type Burst struct {
	// N is which reply of the window this is: 1 pushes now; later ones
	// are held for the summary.
	N int
	// PrevRow is the inbox row this reply's row replaces ("" for the first).
	PrevRow string
	// Summarize: this machine sends the window's summary push, after Wait.
	Summarize bool
	Wait      time.Duration
}

// One atomic step per reply: start a window or count into it, remember
// this reply's inbox row, and pick who sends the summary (the second
// reply's machine).
var burstScript = redis.NewScript(`
local win, count, row = KEYS[1], KEYS[2], KEYS[3]
local window, graceMS, rowURI = tonumber(ARGV[1]), tonumber(ARGV[2]), ARGV[3]
if redis.call('EXISTS', win) == 0 then
  redis.call('SET', win, '1', 'PX', window)
  redis.call('SET', count, 1, 'PX', window + graceMS)
  redis.call('SET', row, rowURI, 'PX', window + graceMS)
  return {1, '', 0}
end
local n = redis.call('INCR', count)
local prev = redis.call('GET', row) or ''
redis.call('SET', row, rowURI, 'PX', window + graceMS)
return {n, prev, redis.call('PTTL', win)}
`)

func burstKeys(did, root string) []string {
	k := did + ":" + root
	return []string{"thread_win:" + k, "thread_count:" + k, "thread_row:" + k}
}

// Add counts one reply (its inbox row rowURI) into did's window for root.
func (s *Store) Add(ctx context.Context, did, root, rowURI string) (Burst, error) {
	res, err := burstScript.Run(ctx, s.rdb, burstKeys(did, root),
		Window.Milliseconds(), grace.Milliseconds(), rowURI).Slice()
	if err != nil {
		return Burst{}, err
	}
	n, _ := res[0].(int64)
	prev, _ := res[1].(string)
	wait, _ := res[2].(int64)
	b := Burst{N: int(n), PrevRow: prev}
	if b.N == 2 {
		b.Summarize = true
		b.Wait = time.Duration(max(wait, 0)) * time.Millisecond
	}
	return b, nil
}

// Count is how many replies did's current or just-closed window for root
// gathered.
func (s *Store) Count(ctx context.Context, did, root string) int {
	n, _ := s.rdb.Get(ctx, burstKeys(did, root)[1]).Int()
	return n
}
