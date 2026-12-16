package bskynotif

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/oauth"
)

// The app view Courier asks, through the user's PDS.
const appView = "did:web:api.bsky.app#bsky_appview"

// debounce collects a burst of events (a post going viral) into one fetch.
var debounce = 1500 * time.Millisecond

// MaxAge is the oldest notification a fetch delivers; deliver functions
// must remember what they delivered for at least this long.
const maxAge = 23 * time.Hour

// seenKey holds when the user signed in with the grant.
func seenKey(did string) string { return "bsky_seen:" + did }

// upToKey holds the newest indexedAt a fetch has handled: the next fetch
// pages back to it (less pageOverlap), so a burst larger than one page
// between fetches isn't cut off.
func upToKey(did string) string  { return "bsky_upto:" + did }
func fetchKey(did string) string { return "bsky_fetch:" + did }

// expectKey holds records that triggered a fetch and haven't been listed.
func expectKey(did string) string { return "bsky_expect:" + did }
func retryKey(did string) string  { return "bsky_retry:" + did }

// Item is one notification from Bluesky, mapped for Courier.
type Item struct {
	Notif       *classifier.Notification
	AuthorName  string
	AuthorAlias string // handle
	AuthorPic   string
	// Text is the post that notified you (a reply, mention or quote), when
	// there is one.
	Text      string
	IndexedAt time.Time
}

// DeliverFunc delivers one new notification through Courier's usual
// filters, history and push.
type DeliverFunc func(ctx context.Context, it *Item)

type Fetcher struct {
	grants  *Grants
	deliver DeliverFunc
	// SweepEvery is how often RunSweeps fetches each user; set it before
	// starting anything. Default DefaultSweepEvery.
	SweepEvery time.Duration
}

func NewFetcher(g *Grants, deliver DeliverFunc) *Fetcher {
	return &Fetcher{grants: g, deliver: deliver}
}

// Handles reports whether notifications for did come from Bluesky rather
// than the firehose.
func (f *Fetcher) Handles(ctx context.Context, did string) bool {
	return f != nil && f.grants.Has(ctx, did)
}

// Trigger schedules a fetch for did shortly, unless one is already
// scheduled on any machine.
//
// uri is the record that caused the event (a like, a reply). Bluesky can
// take a few seconds to index it; until a fetch has seen it, fetches are
// retried, a few times.
func (f *Fetcher) Trigger(did, uri string) {
	ctx := context.Background()
	if uri != "" {
		f.grants.rdb.SAdd(ctx, expectKey(did), uri)
		f.grants.rdb.Expire(ctx, expectKey(did), time.Minute)
	}
	ok, err := f.grants.rdb.SetNX(ctx, fetchKey(did), "1", debounce).Result()
	if err != nil || !ok {
		return
	}
	f.scheduleFetch(did, debounce)
}

// Retries for records Bluesky hasn't listed yet, after a fetch that missed
// them: waits between fetches.
var retryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second}

func (f *Fetcher) scheduleFetch(did string, after time.Duration) {
	time.AfterFunc(after, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := f.Fetch(ctx, did); err != nil && err != ErrNoGrant {
			log.Printf("bskynotif: fetch for %s: %v", did, err)
		}
		f.retryMissing(ctx, did)
	})
}

// retryMissing schedules another fetch if a record that triggered one
// still hasn't shown up in Bluesky's list, up to len(retryDelays) times.
func (f *Fetcher) retryMissing(ctx context.Context, did string) {
	rdb := f.grants.rdb
	if n, err := rdb.SCard(ctx, expectKey(did)).Result(); err != nil || n == 0 {
		rdb.Del(ctx, retryKey(did))
		return
	}
	attempt, err := rdb.Incr(ctx, retryKey(did)).Result()
	if err != nil {
		return
	}
	rdb.Expire(ctx, retryKey(did), time.Minute)
	if int(attempt) > len(retryDelays) {
		missing, _ := rdb.SMembers(ctx, expectKey(did)).Result()
		log.Printf("bskynotif: %s: Bluesky never listed %v", did, missing)
		rdb.Del(ctx, expectKey(did), retryKey(did))
		return
	}
	// Only one machine schedules each retry.
	if ok, _ := rdb.SetNX(ctx, fetchKey(did), "1", retryDelays[attempt-1]).Result(); ok {
		f.scheduleFetch(did, retryDelays[attempt-1])
	}
}

// Paging: pages of pageLimit, back to the last fetch less pageOverlap
// (Bluesky indexes slightly out of order), at most maxPages per fetch.
const (
	pageLimit   = 100
	pageOverlap = 2 * time.Minute
	maxPages    = 5
)

type listResponse struct {
	Cursor        string `json:"cursor"`
	Notifications []struct {
		URI    string `json:"uri"`
		Author struct {
			DID         string `json:"did"`
			Handle      string `json:"handle"`
			DisplayName string `json:"displayName"`
			Avatar      string `json:"avatar"`
		} `json:"author"`
		Reason        string          `json:"reason"`
		ReasonSubject string          `json:"reasonSubject"`
		Record        json.RawMessage `json:"record"`
		IsRead        bool            `json:"isRead"`
		IndexedAt     string          `json:"indexedAt"`
	} `json:"notifications"`
}

// Fetch reads did's newest notifications and delivers the ones still
// unread in Bluesky that came after sign-in. Each is delivered once: the
// deliver function dedupes, so items Bluesky indexes slightly out of order
// aren't skipped.
func (f *Fetcher) Fetch(ctx context.Context, did string) error {
	// Nothing from before sign-in, and nothing older than the dedupe
	// window.
	floor := time.Now().Add(-maxAge)
	if since, ok := f.timeAt(ctx, seenKey(did)); ok && since.After(floor) {
		floor = since
	}
	// Page back to where the last fetch got to, or to the floor.
	stop := floor
	if upTo, ok := f.timeAt(ctx, upToKey(did)); ok && upTo.Add(-pageOverlap).After(stop) {
		stop = upTo.Add(-pageOverlap)
	}

	resp, err := f.list(ctx, did, "", false)
	if err != nil {
		return err
	}
	f.markFetched(ctx, did)
	// complete is false when a page failed: what lies between the pages
	// read and the last fetch is unread, so the bookmark must stay put.
	complete := true
	for page := 1; resp.Cursor != "" && len(resp.Notifications) > 0; page++ {
		last := resp.Notifications[len(resp.Notifications)-1]
		if at, err := time.Parse(time.RFC3339Nano, last.IndexedAt); err != nil || !at.After(stop) {
			break // reached what the last fetch handled
		}
		if page == maxPages {
			log.Printf("bskynotif: %s: more than %d notifications since the last fetch; delivering the newest", did, maxPages*pageLimit)
			break
		}
		next, err := f.list(ctx, did, resp.Cursor, false)
		if err != nil {
			log.Printf("bskynotif: %s: page %d: %v", did, page+1, err)
			complete = false
			break // deliver what we have
		}
		resp.Cursor = next.Cursor
		resp.Notifications = append(resp.Notifications, next.Notifications...)
	}

	listed := make([]any, 0, len(resp.Notifications))
	for _, n := range resp.Notifications {
		listed = append(listed, n.URI)
	}
	if len(listed) > 0 {
		f.grants.rdb.SRem(ctx, expectKey(did), listed...)
	}

	var items []*Item
	for _, n := range resp.Notifications {
		at, err := time.Parse(time.RFC3339Nano, n.IndexedAt)
		if err != nil || !at.After(floor) || n.IsRead {
			continue // too old, or already seen in Bluesky
		}
		it := mapItem(did, n.URI, n.Reason, n.ReasonSubject, n.Author.DID, n.Record)
		if it == nil {
			continue
		}
		it.AuthorName, it.AuthorAlias, it.AuthorPic = n.Author.DisplayName, n.Author.Handle, n.Author.Avatar
		it.IndexedAt = at
		items = append(items, it)
	}
	// Move the bookmark only when paging reached it, ran out, or hit the
	// cap. After a failed page the next fetch pages back over the same
	// stretch; whatever this fetch delivered is deduplicated downstream.
	if complete {
		var newest time.Time
		for _, n := range resp.Notifications {
			if at, err := time.Parse(time.RFC3339Nano, n.IndexedAt); err == nil && at.After(newest) {
				newest = at
			}
		}
		if old, ok := f.timeAt(ctx, upToKey(did)); !newest.IsZero() && (!ok || newest.After(old)) {
			f.grants.rdb.Set(ctx, upToKey(did), newest.UTC().Format(time.RFC3339Nano), maxAge)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].IndexedAt.Before(items[j].IndexedAt) })
	log.Printf("bskynotif: %s: %d listed, %d new", did, len(resp.Notifications), len(items))
	for _, it := range items {
		f.deliver(ctx, it)
	}
	return nil
}

// timeAt reads an RFC 3339 time stored at key.
func (f *Fetcher) timeAt(ctx context.Context, key string) (time.Time, bool) {
	v, err := f.grants.rdb.Get(ctx, key).Result()
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	return t, err == nil
}

func (f *Fetcher) list(ctx context.Context, did, cursor string, retried bool) (*listResponse, error) {
	gr, err := f.grants.token(ctx, did, retried)
	if err != nil {
		return nil, err
	}
	key, err := oauth.DPoPKeyFromState(gr.DPoP)
	if err != nil {
		return nil, err
	}
	header := http.Header{}
	header.Set("atproto-proxy", appView)
	target := strings.TrimRight(gr.PDS, "/") + "/xrpc/app.bsky.notification.listNotifications?" + pageQuery(cursor)
	status, body, err := oauth.DPoPRequest(ctx, key, gr.AccessToken, "GET", target, header, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized && !retried {
		return f.list(ctx, did, cursor, true) // token rejected early: refresh and retry once
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("listNotifications returned %d: %.300s", status, body)
	}
	var out listResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// mapItem turns a Bluesky notification into Courier's form, or nil for a
// reason Courier doesn't notify about.
func mapItem(forDID, uri, reason, reasonSubject, fromDID string, record json.RawMessage) *Item {
	n := &classifier.Notification{
		FromDID: fromDID, ForDID: forDID, URI: uri, SubjectURI: reasonSubject,
		Collection: collectionOf(uri), Record: record,
	}
	it := &Item{Notif: n}
	n.ViaRepost = reason == "like-via-repost" || reason == "repost-via-repost"
	switch reason {
	case "like", "like-via-repost":
		n.Type = classifier.Like
	case "repost", "repost-via-repost":
		n.Type = classifier.Repost
	case "follow":
		n.Type = classifier.Follow
	case "reply":
		n.Type = classifier.Reply
	case "mention":
		n.Type = classifier.Mention
	case "quote":
		n.Type = classifier.Quote
	default:
		return nil
	}
	switch n.Type {
	case classifier.Reply, classifier.Mention, classifier.Quote:
		var r struct {
			Text  string `json:"text"`
			Reply struct {
				Parent struct {
					URI string `json:"uri"`
				} `json:"parent"`
			} `json:"reply"`
		}
		json.Unmarshal(record, &r)
		it.Text = r.Text
		if n.SubjectURI == "" {
			// What it replied to, as the firehose path has it.
			n.SubjectURI = r.Reply.Parent.URI
		}
	}
	return it
}

func collectionOf(uri string) string {
	parts := strings.SplitN(strings.TrimPrefix(uri, "at://"), "/", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

func pageQuery(cursor string) string {
	q := url.Values{"limit": {strconv.Itoa(pageLimit)}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	return q.Encode()
}
