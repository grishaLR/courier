// Package catchup finds activity Courier missed while it had no working
// stream, and fills it into inboxes (step 11). Nothing found this way is
// pushed: it's old news by the time it's found.
//
// Every machine with a working stream (Spacedust, or the Jetstream standby
// covering for it) moves a shared "covered until" clock forward. When the
// clock has fallen behind by more than Gap, nothing was listening, and the
// first machine to recover records that stretch as a window.
//
// Gap is 5 minutes so routine recoveries aren't windows: a Spacedust
// reconnect's gap replay, and the standby starting 2-2¼ minutes into a
// drop, leave the clock up to ~3¼ minutes behind (with its 30s ticks)
// though nothing was lost. The cost: every machine down at once for under
// 5 minutes isn't caught up.
//
// For each window, microcosm's Constellation is asked what pointed at each
// user (their DID: follows, mentions) and at their recent records (likes,
// replies, quotes, …) during it, told by each record's TID key.
package catchup

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/grishalr/courier-social/internal/counts"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
	"golang.org/x/time/rate"
)

const (
	clockKey   = "catchup:covered_until" // ms
	windowsKey = "catchup:windows"       // zset: "fromMs-toMs" scored by fromMs
	// Keep is how long windows (and their results) are kept and offered.
	Keep = 7 * 24 * time.Hour
)

func resultKey(w Window) string { return "catchup:result:" + w.ID() }

// Window is a stretch when no machine had a working stream.
type Window struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

func (w Window) ID() string {
	return strconv.FormatInt(w.From.UnixMilli(), 10) + "-" + strconv.FormatInt(w.To.UnixMilli(), 10)
}

func parseWindow(id string) (Window, bool) {
	a, b, ok := strings.Cut(id, "-")
	if !ok {
		return Window{}, false
	}
	from, err1 := strconv.ParseInt(a, 10, 64)
	to, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil {
		return Window{}, false
	}
	return Window{From: time.UnixMilli(from).UTC(), To: time.UnixMilli(to).UTC()}, true
}

// tick moves the clock to now and records a window if it had fallen more
// than ARGV[2] ms behind; it returns the window's start, or false.
var tick = redis.NewScript(`
local prev = redis.call('GET', KEYS[1])
redis.call('SET', KEYS[1], ARGV[1])
if prev and tonumber(ARGV[1]) - tonumber(prev) > tonumber(ARGV[2]) then
  redis.call('ZADD', KEYS[2], prev, prev .. '-' .. ARGV[1])
  redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', ARGV[3])
  return prev
end
return false
`)

// Clock is the shared "covered until" clock.
type Clock struct {
	rdb *redis.Client
	// Gap is how far the clock may fall behind before it's a window. It
	// should be a few times the tick interval, so one late tick isn't one.
	Gap time.Duration
	Now func() time.Time
}

func NewClock(rdb *redis.Client) *Clock { return &Clock{rdb: rdb, Gap: 5 * time.Minute, Now: time.Now} }

// Covered is called regularly (every 30s) by a machine whose stream is
// working. It reports a window if one just ended.
func (c *Clock) Covered(ctx context.Context) (Window, bool) {
	now := c.Now()
	res, err := tick.Run(ctx, c.rdb, []string{clockKey, windowsKey},
		now.UnixMilli(), c.Gap.Milliseconds(), now.Add(-Keep).UnixMilli()).Int64()
	if err != nil {
		return Window{}, false
	}
	w := Window{From: time.UnixMilli(res).UTC(), To: now.UTC()}
	log.Printf("catchup: nothing was listening from %s to %s", w.From.Format(time.RFC3339), w.To.Format(time.RFC3339))
	return w, true
}

// Windows lists the windows that ended within Keep, oldest first.
func Windows(ctx context.Context, rdb *redis.Client, now time.Time) []Window {
	ids, err := rdb.ZRangeByScore(ctx, windowsKey, &redis.ZRangeBy{
		Min: strconv.FormatInt(now.Add(-Keep).UnixMilli(), 10), Max: "+inf",
	}).Result()
	if err != nil {
		return nil
	}
	var out []Window
	for _, id := range ids {
		if w, ok := parseWindow(id); ok {
			out = append(out, w)
		}
	}
	return out
}

// Found says how many missed notifications a window's catch-up stored for
// did, and whether it has run for them.
func Found(ctx context.Context, rdb *redis.Client, w Window, did string) (int, bool) {
	v, err := rdb.HGet(ctx, resultKey(w), did).Int()
	if err != nil {
		return 0, false
	}
	return v, true
}

// Link is one record found pointing at a user or their record.
type Link struct {
	Source string    // "collection:path", as Spacedust names it
	Record string    // at:// URI of the record that links
	Target string    // what it points at: the user's DID or record URI
	Made   time.Time // from the record's TID key
}

// Backfiller asks Constellation for links made during a window.
type Backfiller struct {
	rdb  *redis.Client
	sc   *svc.Client
	base string

	// Sources are the links worth a notification, as Spacedust names them
	// ("app.bsky.feed.like:subject.uri"); others are ignored.
	Sources map[string]bool
	// Targets lists what to ask about for a user: their DID and their
	// records from before the window ended.
	Targets func(ctx context.Context, did string, w Window) []string
	// Deliver stores a found link as a notification (never pushes); it
	// reports whether it stored one.
	Deliver func(ctx context.Context, did string, l Link) bool

	// MaxPages caps getBacklinks pages per target and source.
	MaxPages int
	// MaxStore caps what one window stores for one user: the newest are
	// kept, so a busy outage doesn't push the whole inbox out.
	MaxStore int
	// Limit paces requests to Constellation (microcosm's public
	// instance): one run can make thousands.
	Limit *rate.Limiter
}

func NewBackfiller(rdb *redis.Client, sc *svc.Client, constellationURL string) *Backfiller {
	return &Backfiller{rdb: rdb, sc: sc, base: strings.TrimRight(constellationURL, "/"), MaxPages: 3, MaxStore: 25,
		Limit: rate.NewLimiter(5, 5)}
}

// User runs a window's catch-up for one user and records how many it
// stored: the newest MaxStore links, delivered oldest first. If every
// target failed (Constellation unreachable) or the run ran out of time,
// nothing is recorded, so it's tried again; a target that failed alone (a
// huge account timing out) is skipped.
func (b *Backfiller) User(ctx context.Context, did string, w Window) (int, error) {
	targets := b.Targets(ctx, did, w)
	var links []Link
	var lastErr error
	failed := 0
	for _, target := range targets {
		found, err := b.linksTo(ctx, target, w)
		if err != nil {
			failed++
			lastErr = err
			continue
		}
		for _, l := range found {
			if !strings.HasPrefix(l.Record, "at://"+did+"/") { // not their own
				links = append(links, l)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err // cut short: the targets left weren't asked
	}
	if failed == len(targets) && lastErr != nil {
		return 0, lastErr
	}
	sort.Slice(links, func(i, j int) bool { return links[i].Made.After(links[j].Made) })
	stored := 0
	var chosen []Link
	seen := map[string]bool{}
	for _, l := range links {
		if len(chosen) >= b.MaxStore {
			break
		}
		if seen[l.Record] { // a reply that also mentions them
			continue
		}
		seen[l.Record] = true
		chosen = append(chosen, l)
	}
	for i := len(chosen) - 1; i >= 0; i-- {
		if b.Deliver(ctx, did, chosen[i]) {
			stored++
		}
	}
	wctx := context.WithoutCancel(ctx)
	b.rdb.HSet(wctx, resultKey(w), did, stored)
	b.rdb.Expire(wctx, resultKey(w), Keep)
	return stored, nil
}

// bracketed matches "[...]" in a Constellation path.
var bracketed = regexp.MustCompile(`\[[^\]]*\]`)

// spacedustPath turns Constellation's path (".facets[].features[app.bsky.
// richtext.facet#mention].did") into Spacedust's ("facets.features.did").
func spacedustPath(p string) string {
	return strings.TrimPrefix(bracketed.ReplaceAllString(p, ""), ".")
}

// wanted reports whether a link source is one of b.Sources. A record's
// subject may be the URI itself ("subject") or a strong ref
// ("subject.uri"), whatever the catalog wrote, so either matches.
func (b *Backfiller) wanted(source string) bool {
	if b.Sources[source] {
		return true
	}
	if s, ok := strings.CutSuffix(source, ":subject"); ok {
		return b.Sources[s+":subject.uri"]
	}
	if s, ok := strings.CutSuffix(source, ":subject.uri"); ok {
		return b.Sources[s+":subject"]
	}
	return false
}

// get is GetJSON to Constellation, paced by Limit.
func (b *Backfiller) get(ctx context.Context, u string, out any) error {
	if b.Limit != nil {
		if err := b.Limit.Wait(ctx); err != nil {
			return err
		}
	}
	return b.sc.GetJSON(ctx, svc.Constellation, u, out)
}

func (b *Backfiller) linksTo(ctx context.Context, target string, w Window) ([]Link, error) {
	var all struct {
		Links map[string]map[string]struct {
			Records int `json:"records"`
		} `json:"links"`
	}
	if err := b.get(ctx, b.base+"/links/all?"+url.Values{"target": {target}}.Encode(), &all); err != nil {
		return nil, err
	}
	var out []Link
	for collection, paths := range all.Links {
		for path, n := range paths {
			if n.Records == 0 {
				continue
			}
			source := collection + ":" + spacedustPath(path)
			if !b.wanted(source) {
				continue
			}
			found, err := b.backlinks(ctx, target, collection+":"+strings.TrimPrefix(path, "."), w)
			if err != nil {
				return nil, err
			}
			for i := range found {
				found[i].Source = source
			}
			out = append(out, found...)
		}
	}
	return out, nil
}

// backlinks pages through getBacklinks (newest first) until a page is
// wholly older than the window.
func (b *Backfiller) backlinks(ctx context.Context, target, source string, w Window) ([]Link, error) {
	// A little either side: TIDs are the client's clock.
	from, to := w.From.Add(-time.Minute), w.To.Add(time.Minute)
	var out []Link
	cursor := ""
	for page := 0; page < b.MaxPages; page++ {
		q := url.Values{"subject": {target}, "source": {source}, "limit": {"100"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var res struct {
			Records []struct {
				DID        string `json:"did"`
				Collection string `json:"collection"`
				Rkey       string `json:"rkey"`
			} `json:"records"`
			Cursor *string `json:"cursor"`
		}
		if err := b.get(ctx, b.base+"/xrpc/blue.microcosm.links.getBacklinks?"+q.Encode(), &res); err != nil {
			return nil, err
		}
		newer := false
		for _, r := range res.Records {
			made, ok := counts.TIDTime(r.Rkey)
			if !ok {
				continue
			}
			if !made.Before(from) {
				newer = true
			}
			if made.Before(from) || made.After(to) {
				continue
			}
			out = append(out, Link{Record: fmt.Sprintf("at://%s/%s/%s", r.DID, r.Collection, r.Rkey), Target: target, Made: made})
		}
		if !newer || res.Cursor == nil || *res.Cursor == "" {
			break
		}
		cursor = *res.Cursor
	}
	return out, nil
}

// String is for logs.
func (w Window) String() string {
	b, _ := json.Marshal(w)
	return string(b)
}

// RepoTargets returns a Targets function: the user's DID, their last 30
// Bluesky posts made before the window ended, and their last 10 such
// records in each collection under one of prefixes (other apps'
// namespaces). A repo that can't be read gives just the DID.
func RepoTargets(sc *svc.Client, resolvePDS func(ctx context.Context, did string) string, prefixes []string) func(context.Context, string, Window) []string {
	// list pages back (newest first) past records made after before, up
	// to 5 pages.
	list := func(ctx context.Context, pds, did, collection string, want int, before time.Time) []string {
		var out []string
		cursor := ""
		for page := 0; page < 5 && len(out) < want; page++ {
			q := url.Values{"repo": {did}, "collection": {collection}, "limit": {"100"}}
			if cursor != "" {
				q.Set("cursor", cursor)
			}
			var res struct {
				Records []struct {
					URI string `json:"uri"`
				} `json:"records"`
				Cursor string `json:"cursor"`
			}
			if sc.GetJSON(ctx, svc.PDS, pds+"/xrpc/com.atproto.repo.listRecords?"+q.Encode(), &res) != nil {
				break
			}
			for _, r := range res.Records {
				// Keys that aren't TIDs ("self") can't be dated: keep them.
				if made, ok := counts.TIDTime(r.URI[strings.LastIndex(r.URI, "/")+1:]); ok && made.After(before) {
					continue
				}
				if out = append(out, r.URI); len(out) == want {
					break
				}
			}
			if res.Cursor == "" || len(res.Records) == 0 {
				break
			}
			cursor = res.Cursor
		}
		return out
	}
	return func(ctx context.Context, did string, w Window) []string {
		targets := []string{did}
		pds := strings.TrimRight(resolvePDS(ctx, did), "/")
		if pds == "" {
			return targets
		}
		targets = append(targets, list(ctx, pds, did, "app.bsky.feed.post", 30, w.To)...)
		var repo struct {
			Collections []string `json:"collections"`
		}
		if sc.GetJSON(ctx, svc.PDS, pds+"/xrpc/com.atproto.repo.describeRepo?"+url.Values{"repo": {did}}.Encode(), &repo) != nil {
			return targets
		}
		n := 0
		for _, c := range repo.Collections {
			if strings.HasPrefix(c, "app.bsky.") || !hasPrefix(c, prefixes) {
				continue
			}
			if n++; n > 10 {
				break
			}
			targets = append(targets, list(ctx, pds, did, c, 10, w.To)...)
		}
		return targets
	}
}

func hasPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if p != "" && strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
