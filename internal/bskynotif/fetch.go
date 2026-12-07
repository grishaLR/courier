package bskynotif

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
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
func seenKey(did string) string  { return "bsky_seen:" + did }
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

type listResponse struct {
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
	resp, err := f.list(ctx, did, false)
	if err != nil {
		return err
	}
	f.markFetched(ctx, did)
	// Nothing from before sign-in, and nothing older than the dedupe
	// window.
	floor := time.Now().Add(-maxAge)
	if v, err := f.grants.rdb.Get(ctx, seenKey(did)).Result(); err == nil {
		if since, err := time.Parse(time.RFC3339Nano, v); err == nil && since.After(floor) {
			floor = since
		}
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
	sort.Slice(items, func(i, j int) bool { return items[i].IndexedAt.Before(items[j].IndexedAt) })
	log.Printf("bskynotif: %s: %d listed, %d new", did, len(resp.Notifications), len(items))
	for _, it := range items {
		f.deliver(ctx, it)
	}
	return nil
}

func (f *Fetcher) list(ctx context.Context, did string, retried bool) (*listResponse, error) {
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
	target := strings.TrimRight(gr.PDS, "/") + "/xrpc/app.bsky.notification.listNotifications?" + url.Values{"limit": {"30"}}.Encode()
	status, body, err := oauth.DPoPRequest(ctx, key, gr.AccessToken, "GET", target, header, nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized && !retried {
		return f.list(ctx, did, true) // token rejected early: refresh and retry once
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
