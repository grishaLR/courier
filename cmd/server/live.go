package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/jetstream"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/resolver"
	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

const (
	// liveCooldown is the least time between two pushes to someone about
	// one streamer: a stream restarted is a new record.
	liveCooldown = 30 * time.Minute
	liveWorkers  = 2
	liveQueue    = 256
	// maxLivePushOff is how many streamers who asked for no notifications
	// are checked against who someone follows.
	maxLivePushOff = 300
	// liveFresh is how old a stream's start can be and be announced
	// without looking: older (a replay after an outage, a retry), it may
	// have ended since.
	liveFresh = time.Minute
	// liveSeen is how long after its last sign of life a stream counts as
	// on. Stream.place writes one about every half minute.
	liveSeen = 5 * time.Minute
)

// liveRetry is how long to wait before asking again who follows a
// streamer, when the AppView couldn't say.
var liveRetry = []time.Duration{15 * time.Second, time.Minute, 5 * time.Minute}

// liveWatcher tells Courier users when someone goes live on Stream.place:
// people they added, and people they follow or are mutuals with, as they
// chose. A stream is one record, rewritten every half minute while it
// lasts, so only its creation is news. One whose streamer asked for no
// notifications tells nobody, and that they asked is remembered, for the
// settings to say so.
//
// Stream.place's own switch isn't asked: the apps save every app someone
// isn't on as switched off, which would silence most viewers. This setting
// is off until chosen, so it's switch enough.
type liveWatcher struct {
	sc      *svc.Client
	appView string
	reg     *registry.Registry
	users   func() []string
	enqueue func(*classifier.Notification)
	pds     func(ctx context.Context, did string) string

	queue chan liveJob

	mu   sync.Mutex
	asks map[string]liveAsk // by streamer
	// saveMu is held while saving, so saves happen one at a time and each
	// writes what's known then: an older value can't land last.
	saveMu sync.Mutex
}

// liveAsk is what a streamer's latest stream asks.
type liveAsk struct {
	off   bool
	saved bool // off is, or is about to be, what Redis has
	rev   int  // counts their events, to tell whether one came meanwhile
}

type liveJob struct {
	streamer string
	save     bool                     // save what the streamer asks
	at       time.Time                // when the stream started
	notif    *classifier.Notification // tell people of this
	among    []string                 // only these users (a retry); nil: everyone
	try      int
}

type liveRecord struct {
	EndedAt              string `json:"endedAt"`
	LastSeenAt           string `json:"lastSeenAt"`
	NotificationSettings struct {
		PushNotification *bool `json:"pushNotification"`
	} `json:"notificationSettings"`
}

// pushOff: the streamer asked for no notifications. Not saying is not asking.
func (r liveRecord) pushOff() bool {
	p := r.NotificationSettings.PushNotification
	return p != nil && !*p
}

func newLiveWatcher(sc *svc.Client, appView string, reg *registry.Registry, users func() []string, pds func(context.Context, string) string, enqueue func(*classifier.Notification)) *liveWatcher {
	return &liveWatcher{
		sc: sc, appView: strings.TrimRight(appView, "/"), reg: reg, users: users, pds: pds, enqueue: enqueue,
		queue: make(chan liveJob, liveQueue), asks: map[string]liveAsk{},
	}
}

// run does queued work until ctx is done.
func (w *liveWatcher) run(ctx context.Context) {
	var wg sync.WaitGroup
	for range liveWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case j := <-w.queue:
					w.do(ctx, j)
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	wg.Wait()
}

// onEvent takes a Jetstream commit to a livestream record. It returns at
// once: run's workers do the rest.
func (w *liveWatcher) onEvent(e *jetstream.Event) {
	c := e.Commit
	if c == nil || c.Collection != resolver.LiveCollection || (c.Operation != "create" && c.Operation != "update") {
		return
	}
	var rec liveRecord
	if json.Unmarshal(c.Record, &rec) != nil {
		return
	}
	off := rec.pushOff()
	job := liveJob{streamer: e.Did, at: time.Now()}
	if e.TimeUS > 0 {
		job.at = time.UnixMicro(e.TimeUS) // a replay keeps the original time
	}
	w.mu.Lock()
	ask := w.asks[e.Did]
	job.save = !ask.saved || ask.off != off
	w.asks[e.Did] = liveAsk{off: off, saved: true, rev: ask.rev + 1}
	w.mu.Unlock()
	if c.Operation == "create" && !off && rec.EndedAt == "" {
		job.notif = &classifier.Notification{
			Type:       classifier.Live,
			FromDID:    e.Did,
			Collection: c.Collection,
			URI:        fmt.Sprintf("at://%s/%s/%s", e.Did, c.Collection, c.RKey),
			Record:     c.Record,
		}
	}
	if !job.save && job.notif == nil {
		return
	}
	select {
	case w.queue <- job:
	default:
		if job.save {
			w.unsaved(e.Did)
		}
		log.Printf("live: queue full, dropping %s of %s", c.Operation, e.Did)
	}
}

func (w *liveWatcher) do(ctx context.Context, j liveJob) {
	if j.save {
		w.save(ctx, j.streamer)
	}
	if j.notif == nil {
		return
	}
	var failed []string
	if j.try > 0 || time.Since(j.at) > liveFresh {
		on, err := w.stillOn(ctx, j.notif.URI)
		if err != nil {
			// Not announced without knowing: asked again below.
			log.Printf("live: is %s still on: %v", j.notif.URI, err)
			if failed = j.among; failed == nil {
				failed = w.users()
			}
		} else if !on {
			log.Printf("live: %s is over or asks for no notifications, not announcing", j.notif.URI)
			return
		}
	}
	if failed == nil {
		failed = w.deliver(ctx, j)
	}
	if len(failed) == 0 {
		return
	}
	if j.try >= len(liveRetry) {
		log.Printf("live: giving up on telling %d about %s", len(failed), j.streamer)
		return
	}
	again := liveJob{streamer: j.streamer, notif: j.notif, at: j.at, among: failed, try: j.try + 1}
	time.AfterFunc(liveRetry[j.try], func() {
		select {
		case w.queue <- again:
		case <-ctx.Done():
		default:
			log.Printf("live: queue full, dropping a retry for %s", again.streamer)
		}
	})
}

// save writes what streamer asks, as known now, to Redis.
func (w *liveWatcher) save(ctx context.Context, streamer string) {
	w.saveMu.Lock()
	defer w.saveMu.Unlock()
	w.mu.Lock()
	off := w.asks[streamer].off
	w.mu.Unlock()
	if err := w.reg.SetLivePushOff(ctx, streamer, off); err != nil {
		log.Printf("live: saving what %s asks: %v", streamer, err)
		w.unsaved(streamer)
	}
}

// unsaved has streamer's next event save what they ask.
func (w *liveWatcher) unsaved(streamer string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	ask := w.asks[streamer]
	ask.saved = false
	w.asks[streamer] = ask
}

// stillOn reads a stream as it is now, from the streamer's own repo:
// whether it's going and its streamer wants it announced.
func (w *liveWatcher) stillOn(ctx context.Context, uri string) (bool, error) {
	parsed, err := resolver.ParseATURI(uri)
	if err != nil {
		return false, nil
	}
	pds := w.pds(ctx, parsed.DID)
	if pds == "" {
		return false, errors.New("PDS unknown")
	}
	q := url.Values{"repo": {parsed.DID}, "collection": {parsed.Collection}, "rkey": {parsed.RKey}}
	var res struct {
		Value liveRecord `json:"value"`
	}
	err = w.sc.GetJSON(ctx, svc.PDS, strings.TrimRight(pds, "/")+"/xrpc/com.atproto.repo.getRecord?"+q.Encode(), &res)
	if svc.IsNotFound(err) {
		return false, nil // deleted
	}
	if err != nil {
		return false, err
	}
	if res.Value.EndedAt != "" || res.Value.pushOff() {
		return false, nil
	}
	// One that crashed may never say it ended.
	if seen, err := time.Parse(time.RFC3339Nano, res.Value.LastSeenAt); err == nil && time.Since(seen) > liveSeen {
		return false, nil
	}
	return true, nil
}

// deliver queues the stream for everyone who wants it, and returns the
// users it couldn't tell about.
func (w *liveWatcher) deliver(ctx context.Context, j liveJob) (failed []string) {
	tell := func(did string) {
		one := *j.notif
		one.ForDID = did
		w.enqueue(&one)
	}
	users := j.among
	if users == nil {
		users = w.users()
	}
	levels := map[string]string{}
	var ask []string
	for _, did := range users {
		if did == j.streamer {
			continue
		}
		added, err := w.reg.HasLivePerson(ctx, did, j.streamer)
		if err != nil {
			failed = append(failed, did)
			continue
		}
		if added {
			tell(did)
			continue
		}
		level, err := w.reg.LiveLevel(ctx, did)
		if err != nil {
			failed = append(failed, did)
			continue
		}
		if level != registry.LiveOff {
			levels[did] = level
			ask = append(ask, did)
		}
	}
	for len(ask) > 0 {
		batch := ask[:min(statusOthers, len(ask))]
		ask = ask[len(batch):]
		rels, err := relationships(ctx, w.sc, w.appView, j.streamer, batch)
		if err != nil {
			log.Printf("live: who follows %s: %v", j.streamer, err)
			failed = append(failed, batch...)
			continue
		}
		for _, did := range batch {
			r := rels[did]
			if liveWants(levels[did], r.followedBy, r.following) {
				tell(did)
			}
		}
	}
	return failed
}

// liveWants says whether level lets a streamer through, given whether the
// user follows them and they follow the user.
func liveWants(level string, userFollows, streamerFollows bool) bool {
	switch level {
	case registry.LiveFollows:
		return userFollows
	case registry.LiveMutuals:
		return userFollows && streamerFollows
	}
	return false
}

// relationship is an account's with another: whether it follows them, and
// they it.
type relationship struct{ following, followedBy bool }

// relationships asks the AppView how actor and each of others (at most
// statusOthers) follow each other.
func relationships(ctx context.Context, sc *svc.Client, appView, actor string, others []string) (map[string]relationship, error) {
	q := url.Values{"actor": {actor}, "others": others}
	var res struct {
		Relationships []struct {
			DID        string `json:"did"`
			Following  string `json:"following"`
			FollowedBy string `json:"followedBy"`
		} `json:"relationships"`
	}
	if err := sc.GetJSON(ctx, svc.AppViewStatus, appView+"/xrpc/app.bsky.graph.getRelationships?"+q.Encode(), &res); err != nil {
		return nil, err
	}
	out := make(map[string]relationship, len(res.Relationships))
	for _, r := range res.Relationships {
		out[r.DID] = relationship{following: r.Following != "", followedBy: r.FollowedBy != ""}
	}
	return out, nil
}

// livePushAllowed claims the push about streamer for did, unless one went
// out within liveCooldown. Not knowing, it says yes.
func livePushAllowed(ctx context.Context, rdb *redis.Client, did, streamer string) bool {
	ok, err := rdb.SetNX(ctx, "live_cooldown:"+did+":"+streamer, "1", liveCooldown).Result()
	return err != nil || ok
}

// checkLatest learns from streamer's own repo whether their latest stream
// asked for no notifications, for one Courier may not have seen stream.
func (w *liveWatcher) checkLatest(ctx context.Context, streamer string) {
	w.mu.Lock()
	rev := w.asks[streamer].rev
	w.mu.Unlock()
	pds := w.pds(ctx, streamer)
	if pds == "" {
		return
	}
	q := url.Values{"repo": {streamer}, "collection": {resolver.LiveCollection}, "limit": {"1"}}
	var res struct {
		Records []struct {
			Value liveRecord `json:"value"`
		} `json:"records"`
	}
	if err := w.sc.GetJSON(ctx, svc.PDS, strings.TrimRight(pds, "/")+"/xrpc/com.atproto.repo.listRecords?"+q.Encode(), &res); err != nil {
		log.Printf("live: latest stream of %s: %v", streamer, err)
		return
	}
	if len(res.Records) == 0 {
		return
	}
	w.mu.Lock()
	if w.asks[streamer].rev != rev {
		w.mu.Unlock()
		return // an event came meanwhile: newer than what was read
	}
	w.asks[streamer] = liveAsk{off: res.Records[0].Value.pushOff(), saved: true, rev: rev}
	w.mu.Unlock()
	w.save(ctx, streamer)
}

// quietFollows is who, of the people level covers for did, asked for no
// notifications on their latest stream. An AppView that can't say leaves
// people out.
func (w *liveWatcher) quietFollows(ctx context.Context, did, level string) []string {
	out := []string{}
	if level == registry.LiveOff {
		return out
	}
	off, err := w.reg.LivePushOff(ctx, maxLivePushOff)
	if err != nil {
		log.Printf("live: who asked for no notifications: %v", err)
		return out
	}
	found := make([]map[string]relationship, (len(off)+statusOthers-1)/statusOthers)
	var wg sync.WaitGroup
	for i := range found {
		batch := off[i*statusOthers : min((i+1)*statusOthers, len(off))]
		wg.Add(1)
		go func() {
			defer wg.Done()
			rels, err := relationships(ctx, w.sc, w.appView, did, batch)
			if err != nil {
				log.Printf("live: who %s follows: %v", did, err)
				return
			}
			found[i] = rels
		}()
	}
	wg.Wait()
	for i, streamer := range off {
		r := found[i/statusOthers][streamer]
		if streamer != did && liveWants(level, r.following, r.followedBy) {
			out = append(out, streamer)
		}
	}
	return out
}

// livePerson is someone added by hand. PushOff: their latest stream asked
// for no notifications, so theirs send none until one doesn't.
type livePerson struct {
	DID     string `json:"did"`
	PushOff bool   `json:"pushOff"`
}

type liveSettings struct {
	Level  string       `json:"level"`
	People []livePerson `json:"people"`
	// QuietFollows: people the level covers who asked the same.
	QuietFollows []string `json:"quietFollows"`
}

func liveJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func liveError(w http.ResponseWriter, code int, msg string) {
	liveJSON(w, code, map[string]string{"error": msg})
}

// liveUser is the caller, who must be registered; "" when it answered.
func (w *liveWatcher) liveUser(rw http.ResponseWriter, r *http.Request) string {
	did := handlers.AuthedDID(r)
	if did == "" {
		liveError(rw, http.StatusUnauthorized, "authentication required")
		return ""
	}
	if _, err := w.reg.GetUser(r.Context(), did); err != nil {
		liveError(rw, http.StatusNotFound, "not registered")
		return ""
	}
	return did
}

// GET /preferences/live
func (w *liveWatcher) getSettings(rw http.ResponseWriter, r *http.Request) {
	did := w.liveUser(rw, r)
	if did == "" {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	level, err := w.reg.LiveLevel(ctx, did)
	if err != nil {
		liveError(rw, http.StatusInternalServerError, "failed to get settings")
		return
	}
	people, err := w.reg.LivePeople(ctx, did)
	if err != nil {
		liveError(rw, http.StatusInternalServerError, "failed to get settings")
		return
	}
	out := liveSettings{Level: level, People: []livePerson{}}
	for _, p := range people {
		off, _ := w.reg.IsLivePushOff(ctx, p)
		out.People = append(out.People, livePerson{DID: p, PushOff: off})
	}
	out.QuietFollows = w.quietFollows(ctx, did, level)
	liveJSON(rw, http.StatusOK, out)
}

// PUT /preferences/live {level}
func (w *liveWatcher) putLevel(rw http.ResponseWriter, r *http.Request) {
	did := w.liveUser(rw, r)
	if did == "" {
		return
	}
	var req struct {
		Level string `json:"level"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&req); err != nil {
		liveError(rw, http.StatusBadRequest, "invalid body")
		return
	}
	if err := w.reg.SetLiveLevel(r.Context(), did, req.Level); err != nil {
		if errors.Is(err, registry.ErrBadLiveLevel) {
			liveError(rw, http.StatusBadRequest, "level must be off, mutuals or follows")
		} else {
			liveError(rw, http.StatusInternalServerError, "failed to save")
		}
		return
	}
	liveJSON(rw, http.StatusOK, map[string]string{"status": "updated"})
}

// addPerson is POST /preferences/live/people {actor}: a DID, or a handle
// typed in full. It answers with the person as GET lists them.
func (w *liveWatcher) addPerson(resolve func(handle string) (string, error)) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		did := w.liveUser(rw, r)
		if did == "" {
			return
		}
		var req struct {
			Actor string `json:"actor"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&req); err != nil {
			liveError(rw, http.StatusBadRequest, "invalid body")
			return
		}
		streamer := strings.TrimPrefix(strings.TrimSpace(req.Actor), "@")
		if streamer == "" {
			liveError(rw, http.StatusBadRequest, "actor is required")
			return
		}
		if strings.ContainsAny(streamer, "/ ?#&%") {
			liveError(rw, http.StatusBadRequest, "not an account")
			return
		}
		if !strings.HasPrefix(streamer, "did:") {
			found, err := resolve(strings.ToLower(streamer))
			if err != nil || found == "" {
				liveError(rw, http.StatusNotFound, "couldn't find that account")
				return
			}
			streamer = found
		}
		if (!strings.HasPrefix(streamer, "did:plc:") && !strings.HasPrefix(streamer, "did:web:")) ||
			len(streamer) > 256 {
			liveError(rw, http.StatusBadRequest, "not an account")
			return
		}
		if streamer == did {
			liveError(rw, http.StatusBadRequest, "that's you")
			return
		}
		if err := w.reg.AddLivePerson(r.Context(), did, streamer); err != nil {
			if errors.Is(err, registry.ErrTooManyLivePeople) {
				liveError(rw, http.StatusConflict, err.Error())
			} else {
				liveError(rw, http.StatusInternalServerError, "failed to save")
			}
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		w.checkLatest(ctx, streamer)
		cancel()
		off, _ := w.reg.IsLivePushOff(r.Context(), streamer)
		liveJSON(rw, http.StatusOK, livePerson{DID: streamer, PushOff: off})
	}
}

// DELETE /preferences/live/people?did=
func (w *liveWatcher) removePerson(rw http.ResponseWriter, r *http.Request) {
	did := w.liveUser(rw, r)
	if did == "" {
		return
	}
	streamer := r.URL.Query().Get("did")
	if streamer == "" {
		liveError(rw, http.StatusBadRequest, "did is required")
		return
	}
	if err := w.reg.RemoveLivePerson(r.Context(), did, streamer); err != nil {
		liveError(rw, http.StatusInternalServerError, "failed to save")
		return
	}
	liveJSON(rw, http.StatusOK, map[string]string{"status": "removed"})
}
