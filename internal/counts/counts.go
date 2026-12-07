// Package counts keeps how many people acted on a record ("Alice and 14
// others liked your post"), from microcosm's Constellation.
//
// Nothing is fetched before a push. A count cached in Redis is bumped by
// each new action Courier sees (once per action record, however many
// machines or paths see it), and a background refresh from Constellation
// replaces it with the true count, at most once a minute per record.
//
// An action made before the last refresh is already in Constellation's
// total, so it isn't added again: replays after an outage, the Bluesky
// sweep catching up, and events that arrive after Constellation indexed
// them read the count without inflating it.
package counts

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// Counter reads and refreshes counts. Safe for concurrent use.
type Counter struct {
	rdb  *redis.Client
	sc   *svc.Client
	base string // Constellation's URL; empty turns counts off
	// TTL of a cached count; activity refreshes it long before.
	TTL time.Duration
	// RefreshEvery is the least time between refreshes of one record.
	RefreshEvery time.Duration

	wg sync.WaitGroup
}

// lag is how long Constellation may take to index an action: one made
// this long before a refresh may not be in its total yet, so it's added.
const lag = 5 * time.Second

func New(rdb *redis.Client, sc *svc.Client, constellationURL string) *Counter {
	return &Counter{rdb: rdb, sc: sc, base: strings.TrimRight(constellationURL, "/"), TTL: 6 * time.Hour, RefreshEvery: time.Minute}
}

func countKey(subject, source string) string { return "count:" + source + ":" + subject }
func seenKey(subject, source string) string  { return "count_seen:" + source + ":" + subject }
func gateKey(subject, source string) string  { return "count_gate:" + source + ":" + subject }

// note adds one action to a cached count (a hash: n, and at, when the
// refresh ran, in ms), once per action record and only if the action is
// newer than the refresh, and returns the total; -1 when nothing is cached.
// ARGV: action URI, seen-set TTL ms, action time ms, lag ms.
var note = redis.NewScript(`
local n = redis.call('HGET', KEYS[1], 'n')
if not n then return -1 end
local at = tonumber(redis.call('HGET', KEYS[1], 'at')) or 0
if tonumber(ARGV[3]) <= at - tonumber(ARGV[4]) then return tonumber(n) end
if redis.call('SADD', KEYS[2], ARGV[1]) == 1 then
  redis.call('PEXPIRE', KEYS[2], ARGV[2])
  return redis.call('HINCRBY', KEYS[1], 'n', 1)
end
return tonumber(n)
`)

// Note records the action actionURI, made at made, on subject and returns
// the total number of such actions, this one included, if a count is
// cached. It never calls out, so it's safe before a push. A zero made
// counts as now.
func (c *Counter) Note(ctx context.Context, subject, source, actionURI string, made time.Time) (int, bool) {
	if c == nil || c.base == "" || subject == "" || source == "" {
		return 0, false
	}
	if made.IsZero() {
		made = time.Now()
	}
	n, err := note.Run(ctx, c.rdb, []string{countKey(subject, source), seenKey(subject, source)},
		actionURI, c.TTL.Milliseconds(), made.UnixMilli(), lag.Milliseconds()).Int()
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// Refresh fetches subject's count from Constellation in the background and
// caches it, unless it was refreshed within RefreshEvery (on any machine).
func (c *Counter) Refresh(subject, source string) {
	if c == nil || c.base == "" || subject == "" || source == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if !c.rdb.SetNX(ctx, gateKey(subject, source), "1", c.RefreshEvery).Val() {
		cancel()
		return
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer cancel()
		started := time.Now()
		total, err := c.fetch(ctx, subject, source)
		if err != nil {
			log.Printf("⚠️ counts: %s on %s: %v", source, subject, err)
			return
		}
		// The new total includes every action so far: start counting
		// new ones afresh.
		c.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
			// at is when the fetch started: anything made before then
			// (less Constellation's lag) is in total.
			p.HSet(ctx, countKey(subject, source), "n", total, "at", started.UnixMilli())
			p.PExpire(ctx, countKey(subject, source), c.TTL)
			p.Del(ctx, seenKey(subject, source))
			return nil
		})
	}()
}

// Wait waits for background refreshes (tests, shutdown).
func (c *Counter) Wait() { c.wg.Wait() }

func (c *Counter) fetch(ctx context.Context, subject, source string) (int, error) {
	u := c.base + "/xrpc/blue.microcosm.links.getBacklinksCount?" + url.Values{
		"subject": {subject}, "source": {source},
	}.Encode()
	var out struct {
		Total int `json:"total"`
	}
	if err := c.sc.GetJSON(ctx, svc.Constellation, u, &out); err != nil {
		return 0, err
	}
	return out.Total, nil
}

// Source is the Constellation source ("collection:path") of an action
// record pointing at subject: where in the record the subject's URI sits.
// It's found by looking, so any app's record works without knowing its
// lexicon. "" if the URI isn't in the record, or only inside a list.
func Source(collection string, record json.RawMessage, subject string) string {
	if collection == "" || len(record) == 0 || subject == "" {
		return ""
	}
	var v any
	if json.Unmarshal(record, &v) != nil {
		return ""
	}
	if path := find(v, subject, ""); path != "" {
		return collection + ":" + path
	}
	return ""
}

func find(v any, target, path string) string {
	switch t := v.(type) {
	case string:
		if t == target && path != "" {
			return path
		}
	case map[string]any:
		// Sorted, so the answer doesn't depend on map order.
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			if found := find(t[k], target, p); found != "" {
				return found
			}
		}
	}
	return ""
}

// Made is when an action record was made: from its record key when that's
// a TID (most apps' keys), else its record's createdAt; zero if neither.
func Made(uri string, record json.RawMessage) time.Time {
	if t, ok := TIDTime(uri[strings.LastIndex(uri, "/")+1:]); ok {
		return t
	}
	var r struct {
		CreatedAt string `json:"createdAt"`
	}
	if json.Unmarshal(record, &r) == nil {
		if t, err := time.Parse(time.RFC3339, r.CreatedAt); err == nil {
			return t
		}
	}
	return time.Time{}
}

const tidChars = "234567abcdefghijklmnopqrstuvwxyz"

// TIDTime decodes the time in a TID record key (13 base32-sortable
// characters: 53 bits of microseconds, then 10 of clock id). Times outside
// 2023 to an hour from now are refused, as not a real TID.
func TIDTime(rkey string) (time.Time, bool) {
	if len(rkey) != 13 {
		return time.Time{}, false
	}
	var v uint64
	for i := 0; i < len(rkey); i++ {
		d := strings.IndexByte(tidChars, rkey[i])
		if d < 0 {
			return time.Time{}, false
		}
		v = v<<5 | uint64(d)
	}
	if v>>63 != 0 {
		return time.Time{}, false
	}
	t := time.UnixMicro(int64(v >> 10))
	if t.Before(time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)) || t.After(time.Now().Add(time.Hour)) {
		return time.Time{}, false
	}
	return t, true
}
