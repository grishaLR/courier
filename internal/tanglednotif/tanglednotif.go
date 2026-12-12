// Package tanglednotif reads a user's notifications from Tangled's own
// notification service, for users who granted it at sign-in.
//
// Tangled works out who each event is for (a repo's owner, its
// collaborators, people in a thread) and some events can't be seen any
// other way: issues ("tickets") are written into the repo's own DID on its
// knot, not by the person who opened them. The streams still deliver what
// they see (stars, follows) the moment it happens; this fills in the rest,
// and the two are deduplicated by record URI downstream.
//
// The call goes straight to the service with a service-auth token the
// user's PDS issues for that one method, as Tangled's own clients do.
package tanglednotif

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/grishalr/courier-social/internal/bskynotif"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/oauth"
)

const (
	// Service is Tangled's notification service, the audience of the
	// service-auth token.
	Service = "did:web:notifs.tangled.network"
	// Method lists a user's notifications.
	Method = "org.tangled.temp.notification.listNotifications"
	// Scope is asked for at sign-in, beside Bluesky's: this one method,
	// whatever service DID Tangled serves it from.
	Scope = "rpc:" + Method + "?aud=*"

	defaultEndpoint = "https://notifs.tangled.network"
)

// Collection stands in for a notification without a record URI, so it
// still counts as Tangled's (per-app settings, icon).
const Collection = "org.tangled.temp.notification"

// ErrNotGranted means the user has no grant, or one without Tangled's scope.
var ErrNotGranted = errors.New("tangled notifications not granted")

// Paging and timing.
const (
	pageLimit     = 50
	maxPages      = 3
	pageOverlap   = 2 * time.Minute
	maxAge        = 23 * time.Hour
	DefaultSweep  = 5 * time.Minute
	firstSweep    = 45 * time.Second
	concurrency   = 4
	serviceAuthIn = 60 // seconds the service-auth token lasts
)

// Keys hold, per user: when Tangled was first read for them (nothing from
// before is delivered), how far the last fetch got, and this round's claim.
func seenKey(did string) string  { return "tangled_seen:" + did }
func upToKey(did string) string  { return "tangled_upto:" + did }
func sweepKey(did string) string { return "tangled_sweep:" + did }

// Keys returns every key kept for a user.
func Keys(did string) []string { return []string{seenKey(did), upToKey(did), sweepKey(did)} }

// Row is one of Tangled's notifications.
type Row struct {
	ID        json.RawMessage `json:"id,omitempty"`
	URI       string          `json:"uri,omitempty"`
	RepoDID   string          `json:"repoDid,omitempty"`
	IssueAt   string          `json:"issueAt,omitempty"`
	PullAt    string          `json:"pullAt,omitempty"`
	Type      string          `json:"type"`
	ActorDID  string          `json:"actorDid"`
	CreatedAt string          `json:"createdAt"`
	Read      bool            `json:"read"`
}

type listResponse struct {
	Notifications []Row  `json:"notifications"`
	Cursor        string `json:"cursor,omitempty"`
}

// Item is a notification mapped for Courier.
type Item struct {
	Notif     *classifier.Notification
	Kind      string // Tangled's type, e.g. "issue_created"
	CreatedAt time.Time
}

// DeliverFunc delivers one notification through Courier's usual filters,
// dedup, history and push.
type DeliverFunc func(ctx context.Context, it *Item)

type Fetcher struct {
	grants   *bskynotif.Grants
	rdb      *redis.Client
	deliver  DeliverFunc
	client   *http.Client
	endpoint string
	// RepoRecord maps a repo's own DID to the record that declares it, to
	// stand as the subject (as the streams do). Optional.
	RepoRecord func(repoDID string) string
	// SweepEvery is how often each user is fetched. Default DefaultSweep.
	SweepEvery time.Duration
}

func NewFetcher(g *bskynotif.Grants, rdb *redis.Client, client *http.Client, deliver DeliverFunc) *Fetcher {
	return &Fetcher{grants: g, rdb: rdb, client: client, deliver: deliver, endpoint: defaultEndpoint}
}

// Fetch reads did's newest Tangled notifications and delivers those that
// are unread, newer than the last fetch, and from after Tangled was first
// read for them.
func (f *Fetcher) Fetch(ctx context.Context, did string) error {
	now := time.Now()
	seen, ok := f.timeAt(ctx, seenKey(did))
	if !ok {
		// First read: everything listed now predates it.
		f.rdb.Set(ctx, seenKey(did), now.UTC().Format(time.RFC3339Nano), 0)
		seen = now
	}
	floor := now.Add(-maxAge)
	if seen.After(floor) {
		floor = seen
	}
	if upTo, ok := f.timeAt(ctx, upToKey(did)); ok && upTo.Add(-pageOverlap).After(floor) {
		floor = upTo.Add(-pageOverlap)
	}

	var rows []Row
	cursor := ""
	for page := 0; page < maxPages; page++ {
		resp, err := f.list(ctx, did, cursor)
		if err != nil {
			if page == 0 {
				return err
			}
			log.Printf("tanglednotif: %s: page %d: %v", did, page+1, err)
			break
		}
		rows = append(rows, resp.Notifications...)
		if resp.Cursor == "" || len(resp.Notifications) == 0 {
			break
		}
		if at, ok := parseTime(resp.Notifications[len(resp.Notifications)-1].CreatedAt); !ok || !at.After(floor) {
			break
		}
		cursor = resp.Cursor
	}

	var newest time.Time
	var items []*Item
	for i := range rows {
		at, ok := parseTime(rows[i].CreatedAt)
		if !ok {
			continue
		}
		if at.After(newest) {
			newest = at
		}
		if !at.After(floor) || rows[i].Read {
			continue
		}
		it := f.mapRow(did, &rows[i])
		if it == nil {
			log.Printf("tanglednotif: %s: skipping %q", did, rows[i].Type)
			continue
		}
		it.CreatedAt = at
		items = append(items, it)
	}
	if old, ok := f.timeAt(ctx, upToKey(did)); !newest.IsZero() && (!ok || newest.After(old)) {
		f.rdb.Set(ctx, upToKey(did), newest.UTC().Format(time.RFC3339Nano), maxAge)
	}
	if len(items) > 0 {
		log.Printf("tanglednotif: %s: %d listed, %d new", did, len(rows), len(items))
	}
	// Oldest first, as they happened.
	for i := len(items) - 1; i >= 0; i-- {
		f.deliver(ctx, items[i])
	}
	return nil
}

// mapRow turns a Tangled notification into Courier's form, or nil for a
// kind Courier doesn't notify about.
func (f *Fetcher) mapRow(did string, r *Row) *Item {
	var t classifier.NotificationType
	switch r.Type {
	case "repo_starred":
		t = classifier.Star
	case "followed":
		t = classifier.Follow
	case "issue_created":
		t = classifier.Issue
	case "pull_created":
		t = classifier.PullRequest
	case "issue_commented", "pull_commented":
		t = classifier.Comment
	case "user_mentioned":
		t = classifier.Mention
	case "collaborator_invited", "knot_invited":
		t = classifier.Invite
	default:
		// State changes (closed, merged, reopened, assigned) aren't pushed.
		return nil
	}
	if r.ActorDID == "" || r.ActorDID == did {
		return nil
	}
	subject := r.IssueAt
	if subject == "" {
		subject = r.PullAt
	}
	if subject == "" && r.RepoDID != "" {
		if f.RepoRecord != nil {
			subject = f.RepoRecord(r.RepoDID)
		}
		if subject == "" {
			subject = "at://" + r.RepoDID
		}
	}
	uri := r.URI
	if uri == "" {
		// The thing itself, when Tangled doesn't say which record: an issue
		// or pull opened is that issue or pull.
		switch t {
		case classifier.Issue, classifier.PullRequest:
			uri = subject
		}
	}
	if uri == "" {
		uri = fmt.Sprintf("tangled:%s:%s:%s:%s", r.Type, r.ActorDID, subject, r.CreatedAt)
	}
	collection := Collection
	if c := collectionOf(uri); c != "" {
		collection = c
	}
	return &Item{
		Kind: r.Type,
		Notif: &classifier.Notification{
			Type: t, FromDID: r.ActorDID, ForDID: did, URI: uri, SubjectURI: subject, Collection: collection,
		},
	}
}

func collectionOf(uri string) string {
	if !strings.HasPrefix(uri, "at://") {
		return ""
	}
	parts := strings.SplitN(strings.TrimPrefix(uri, "at://"), "/", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

func (f *Fetcher) list(ctx context.Context, did, cursor string) (*listResponse, error) {
	token, err := f.serviceAuth(ctx, did, false)
	if err != nil {
		return nil, err
	}
	q := url.Values{"limit": {strconv.Itoa(pageLimit)}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", f.endpoint+"/xrpc/"+Method+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned %d: %.300s", Method, resp.StatusCode, body)
	}
	var out listResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// serviceAuth asks the user's PDS for a token good for Method at Service,
// for a minute.
func (f *Fetcher) serviceAuth(ctx context.Context, did string, retried bool) (string, error) {
	gr, err := f.grants.Token(ctx, did, retried)
	if errors.Is(err, bskynotif.ErrNoGrant) {
		return "", ErrNotGranted
	}
	if err != nil {
		return "", err
	}
	if !gr.Allows(Method) {
		return "", ErrNotGranted
	}
	key, err := oauth.DPoPKeyFromState(gr.DPoP)
	if err != nil {
		return "", err
	}
	q := url.Values{
		"aud": {Service},
		"lxm": {Method},
		"exp": {strconv.FormatInt(time.Now().Unix()+serviceAuthIn, 10)},
	}
	target := strings.TrimRight(gr.PDS, "/") + "/xrpc/com.atproto.server.getServiceAuth?" + q.Encode()
	status, body, err := oauth.DPoPRequest(ctx, key, gr.AccessToken, "GET", target, nil, nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusUnauthorized && !retried {
		return f.serviceAuth(ctx, did, true) // token refused early: refresh once
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("getServiceAuth returned %d: %.300s", status, body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", fmt.Errorf("getServiceAuth: no token")
	}
	return out.Token, nil
}

// Sweep fetches every user in dids not fetched this round, on whichever
// machine claims them first. Users without the grant cost one Redis read.
func (f *Fetcher) Sweep(ctx context.Context, dids []string) {
	if f == nil {
		return
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, did := range dids {
		if ctx.Err() != nil {
			break
		}
		if !f.grants.Has(ctx, did) {
			continue
		}
		claimed, err := f.rdb.SetNX(ctx, sweepKey(did), "1", f.every()-f.every()/10).Result()
		if err != nil || !claimed {
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if err := f.Fetch(fctx, did); err != nil && !errors.Is(err, ErrNotGranted) {
				log.Printf("tanglednotif: fetch for %s: %v", did, err)
			}
		}()
	}
	wg.Wait()
}

// RunSweeps sweeps the users dids returns, every SweepEvery, until ctx ends.
func (f *Fetcher) RunSweeps(ctx context.Context, dids func() []string) {
	if f == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(firstSweep):
		f.Sweep(ctx, dids())
	}
	t := time.NewTicker(f.every())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f.Sweep(ctx, dids())
		}
	}
}

func (f *Fetcher) every() time.Duration {
	if f.SweepEvery > 0 {
		return f.SweepEvery
	}
	return DefaultSweep
}

func (f *Fetcher) timeAt(ctx context.Context, key string) (time.Time, bool) {
	v, err := f.rdb.Get(ctx, key).Result()
	if err != nil {
		return time.Time{}, false
	}
	return parseTime(v)
}

func parseTime(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil
}
