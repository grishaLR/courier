package threads

import (
	"context"
	"strconv"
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
	// Window identifies the window, for its summary's Count.
	Window int64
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
// reply's machine). Each window counts under its own key, so a reply
// opening the next window as one closes can't reset the count its
// summary is about to read.
var burstScript = redis.NewScript(`
local win, seq, row, countPrefix = KEYS[1], KEYS[2], KEYS[3], ARGV[4]
local window, graceMS, rowURI = tonumber(ARGV[1]), tonumber(ARGV[2]), ARGV[3]
local id = redis.call('GET', win)
if not id then
  id = redis.call('INCR', seq)
  redis.call('PEXPIRE', seq, window * 10)
  redis.call('SET', win, id, 'PX', window)
  redis.call('SET', countPrefix .. id, 1, 'PX', window + graceMS)
  redis.call('SET', row, rowURI, 'PX', window + graceMS)
  return {1, '', 0, id}
end
local n = redis.call('INCR', countPrefix .. id)
local prev = redis.call('GET', row) or ''
redis.call('SET', row, rowURI, 'PX', window + graceMS)
return {n, prev, redis.call('PTTL', win), id}
`)

func burstKeys(did, root string) []string {
	k := did + ":" + root
	return []string{"thread_win:" + k, "thread_winseq:" + k, "thread_row:" + k}
}

func countPrefix(did, root string) string { return "thread_count:" + did + ":" + root + ":" }

// Add counts one reply (its inbox row rowURI) into did's window for root.
func (s *Store) Add(ctx context.Context, did, root, rowURI string) (Burst, error) {
	res, err := burstScript.Run(ctx, s.rdb, burstKeys(did, root),
		Window.Milliseconds(), grace.Milliseconds(), rowURI, countPrefix(did, root)).Slice()
	if err != nil {
		return Burst{}, err
	}
	n, _ := res[0].(int64)
	prev, _ := res[1].(string)
	wait, _ := res[2].(int64)
	b := Burst{N: int(n), PrevRow: prev, Window: toInt64(res[3])}
	if b.N == 2 {
		b.Summarize = true
		b.Wait = time.Duration(max(wait, 0)) * time.Millisecond
	}
	return b, nil
}

// Count is how many replies did's window for root gathered.
func (s *Store) Count(ctx context.Context, did, root string, window int64) int {
	n, _ := s.rdb.Get(ctx, countPrefix(did, root)+strconv.FormatInt(window, 10)).Int()
	return n
}

// toInt64 reads a script result that may come back as a number or text.
func toInt64(v interface{}) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	}
	return 0
}
