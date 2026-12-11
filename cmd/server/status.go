package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/jetstream"
	"github.com/grishalr/courier-social/internal/resolver"
	"github.com/grishalr/courier-social/internal/svc"
)

const (
	// statusFollowersTTL is how long who follows a status poster is
	// remembered: a follow made since shows up after at most this long.
	statusFollowersTTL = 10 * time.Minute
	// statusOthers is how many accounts one getRelationships call checks.
	statusOthers = 30
	// statusBusy is how many statuses are looked into at once; more wait.
	statusBusy = 4
)

// statusWatcher tells Courier users when someone they follow on Bluesky
// posts a status on status.zzstoatzz.io. The status names nobody, so it's
// not a link to anyone: who follows its author is asked of Bluesky's
// AppView, once per author per few minutes, for every user at once.
type statusWatcher struct {
	sc      *svc.Client
	appView string
	users   func() []string // Courier users now
	enqueue func(*classifier.Notification)
	now     func() time.Time

	mu    sync.Mutex
	cache map[string]statusFollowers // author → who of the users follows them
	busy  chan struct{}
}

type statusFollowers struct {
	users map[string]bool
	until time.Time
}

func newStatusWatcher(sc *svc.Client, appView string, users func() []string, enqueue func(*classifier.Notification)) *statusWatcher {
	return &statusWatcher{
		sc: sc, appView: strings.TrimRight(appView, "/"), users: users, enqueue: enqueue, now: time.Now,
		cache: map[string]statusFollowers{},
		busy:  make(chan struct{}, statusBusy),
	}
}

// onEvent takes a Jetstream commit; anything but a new status is ignored.
// It returns at once: the AppView is asked in the background.
func (w *statusWatcher) onEvent(ctx context.Context, e *jetstream.Event) {
	c := e.Commit
	if c == nil || c.Operation != "create" || c.Collection != resolver.StatusCollection {
		return
	}
	var rec struct {
		Expires string `json:"expires"`
	}
	if json.Unmarshal(c.Record, &rec) != nil {
		return
	}
	// Already over (posted with an expiry in the past, or replayed late).
	if t, err := time.Parse(time.RFC3339Nano, rec.Expires); err == nil && !t.After(w.now()) {
		return
	}
	notif := classifier.Notification{
		Type:       classifier.Status,
		FromDID:    e.Did,
		Collection: c.Collection,
		URI:        fmt.Sprintf("at://%s/%s/%s", e.Did, c.Collection, c.RKey),
		Record:     c.Record,
	}
	go func() {
		select {
		case w.busy <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-w.busy }()
		w.deliver(ctx, notif)
	}()
}

// deliver queues the status for every user following its author.
func (w *statusWatcher) deliver(ctx context.Context, n classifier.Notification) {
	followers, err := w.followers(ctx, n.FromDID)
	if err != nil {
		log.Printf("status: who follows %s: %v", n.FromDID, err)
		return
	}
	for _, did := range followers {
		one := n
		one.ForDID = did
		w.enqueue(&one)
	}
}

// followers returns the users who follow author, from the cache when it's
// fresh. Users who joined since it was filled are asked about then.
func (w *statusWatcher) followers(ctx context.Context, author string) ([]string, error) {
	users := w.users()
	now := w.now()
	w.mu.Lock()
	known, ok := w.cache[author]
	w.mu.Unlock()
	if !ok || now.After(known.until) {
		known = statusFollowers{users: map[string]bool{}, until: now.Add(statusFollowersTTL)}
	}
	var ask []string
	for _, u := range users {
		if _, asked := known.users[u]; !asked && u != author {
			ask = append(ask, u)
		}
	}
	for len(ask) > 0 {
		n := min(statusOthers, len(ask))
		got, err := w.followedBy(ctx, author, ask[:n])
		if err != nil {
			return nil, err
		}
		for _, u := range ask[:n] {
			known.users[u] = got[u]
		}
		ask = ask[n:]
	}
	w.mu.Lock()
	w.cache[author] = known
	for a, f := range w.cache { // forget authors gone quiet
		if now.After(f.until) {
			delete(w.cache, a)
		}
	}
	w.mu.Unlock()
	var out []string
	for _, u := range users {
		if known.users[u] {
			out = append(out, u)
		}
	}
	return out, nil
}

// followedBy asks the AppView which of others follow actor.
func (w *statusWatcher) followedBy(ctx context.Context, actor string, others []string) (map[string]bool, error) {
	q := url.Values{"actor": {actor}}
	for _, o := range others {
		q.Add("others", o)
	}
	var res struct {
		Relationships []struct {
			DID        string `json:"did"`
			FollowedBy string `json:"followedBy"`
		} `json:"relationships"`
	}
	if err := w.sc.GetJSON(ctx, svc.AppView, w.appView+"/xrpc/app.bsky.graph.getRelationships?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range res.Relationships {
		if r.FollowedBy != "" {
			out[r.DID] = true
		}
	}
	return out, nil
}
