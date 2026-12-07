// Package counts keeps how many people acted on a record ("Alice and 14
// others liked your post"), from microcosm's Constellation.
//
// Nothing is fetched before a push. A count cached in Redis is bumped by
// each new action Courier sees (once per action record, however many
// machines or paths see it), and a background refresh from Constellation
// replaces it with the true count, at most once a minute per record.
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

func New(rdb *redis.Client, sc *svc.Client, constellationURL string) *Counter {
	return &Counter{rdb: rdb, sc: sc, base: strings.TrimRight(constellationURL, "/"), TTL: 6 * time.Hour, RefreshEvery: time.Minute}
}

func countKey(subject, source string) string { return "count:" + source + ":" + subject }
func seenKey(subject, source string) string  { return "count_seen:" + source + ":" + subject }
func gateKey(subject, source string) string  { return "count_gate:" + source + ":" + subject }

// note adds one action to a cached count, once per action record, and
// returns the total; -1 when nothing is cached.
var note = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 0 then return -1 end
if redis.call('SADD', KEYS[2], ARGV[1]) == 1 then
  redis.call('PEXPIRE', KEYS[2], ARGV[2])
  return redis.call('INCR', KEYS[1])
end
return tonumber(redis.call('GET', KEYS[1]))
`)

// Note records the action actionURI on subject and returns the total
// number of such actions, this one included, if a count is cached. It
// never calls out, so it's safe before a push.
func (c *Counter) Note(ctx context.Context, subject, source, actionURI string) (int, bool) {
	if c == nil || c.base == "" || subject == "" || source == "" {
		return 0, false
	}
	n, err := note.Run(ctx, c.rdb, []string{countKey(subject, source), seenKey(subject, source)},
		actionURI, c.TTL.Milliseconds()).Int()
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
		total, err := c.fetch(ctx, subject, source)
		if err != nil {
			log.Printf("⚠️ counts: %s on %s: %v", source, subject, err)
			return
		}
		// The new total includes every action so far: start counting
		// new ones afresh.
		c.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.Set(ctx, countKey(subject, source), total, c.TTL)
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
