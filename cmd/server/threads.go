package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/grishalr/courier-social/api/handlers"
	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/grishalr/courier-social/internal/media"
	"github.com/grishalr/courier-social/internal/spacedust"
	"github.com/grishalr/courier-social/internal/threads"
	"github.com/redis/go-redis/v9"
)

// threadSource is the link Spacedust gives for every reply in a thread,
// keyed by the thread's first post.
const threadSource = "app.bsky.feed.post:reply.root.uri"

const (
	threadSweepEvery = time.Hour
	threadSyncEvery  = time.Minute
	threadTitleLen   = 120
	// threadWorkers bounds how many replies are matched at once: each may
	// fetch a few records walking up the thread.
	threadWorkers = 8
	threadBudget  = 10 * time.Second
)

// threadGroup names one account's pushes about one thread, so its
// summary replaces its first push on the phone (32 hex characters).
func threadGroup(did, root string) string {
	sum := sha256.Sum256([]byte(did + "|" + root))
	return hex.EncodeToString(sum[:16])
}

// threadRunner finds who a reply in a followed thread notifies and hands
// each one to deliver.
type threadRunner struct {
	store   *threads.Store
	matcher *threads.Matcher
	fetch   media.Fetch
	deliver func(n *classifier.Notification, root string)
	// followed reports, from memory, whether anyone follows a root: the
	// Jetstream backup reads every post on the network, and only the few
	// in followed threads are worth a look.
	followed func(root string) bool
	slots    chan struct{}
}

func newThreadRunner(store *threads.Store, rdb *redis.Client, fetch media.Fetch,
	followed func(string) bool, deliver func(*classifier.Notification, string)) *threadRunner {
	return &threadRunner{
		store:    store,
		matcher:  &threads.Matcher{Store: store, RDB: rdb, Fetch: threads.Fetch(fetch)},
		fetch:    fetch,
		deliver:  deliver,
		followed: followed,
		slots:    make(chan struct{}, threadWorkers),
	}
}

// onLink takes a reply from the thread stream: its record is fetched for
// where it sits in the thread.
func (t *threadRunner) onLink(ev *spacedust.Event) {
	if ev.Link.Source != threadSource {
		return
	}
	uri := ev.Link.SourceRecord
	t.run(func(ctx context.Context) {
		rec, err := t.fetch(ctx, uri)
		if err != nil || rec == nil {
			if err != nil {
				log.Printf("threads: reading %s: %v", uri, err)
			}
			return
		}
		t.match(ctx, threads.ReadPost(uri, rec))
	})
}

// onPost takes a post from the Jetstream backup, which carries the
// record: covering the thread stream's gaps and outages. Posts outside
// followed threads are dropped here, without touching Redis.
func (t *threadRunner) onPost(uri string, raw json.RawMessage) {
	var rec struct {
		Reply *struct {
			Root struct {
				URI string `json:"uri"`
			} `json:"root"`
		} `json:"reply"`
	}
	if json.Unmarshal(raw, &rec) != nil || rec.Reply == nil || !t.followed(rec.Reply.Root.URI) {
		return
	}
	var full map[string]interface{}
	if json.Unmarshal(raw, &full) != nil {
		return
	}
	p := threads.ReadPost(uri, full)
	t.run(func(ctx context.Context) { t.match(ctx, p) })
}

func (t *threadRunner) match(ctx context.Context, p threads.Post) {
	dids, err := t.matcher.Match(ctx, p)
	if err != nil {
		log.Printf("threads: matching %s: %v", p.URI, err)
		return
	}
	for _, did := range dids {
		t.deliver(&classifier.Notification{
			Type:       classifier.Thread,
			FromDID:    p.Author,
			ForDID:     did,
			Collection: "app.bsky.feed.post",
			URI:        p.URI,
			SubjectURI: p.Parent,
			Source:     threadSource,
		}, p.Root)
	}
}

// run works on a reply off the stream's goroutine, a few at a time.
func (t *threadRunner) run(f func(ctx context.Context)) {
	t.slots <- struct{}{}
	go func() {
		defer func() { <-t.slots }()
		ctx, cancel := context.WithTimeout(context.Background(), threadBudget)
		defer cancel()
		f(ctx)
	}()
}

// syncThreadRoots keeps the thread stream subscribed to every followed
// root: at once when this or another machine announces a change, and every
// minute in case an announcement was missed.
func syncThreadRoots(ctx context.Context, rdb *redis.Client, store *threads.Store, client *spacedust.SubjectClient) {
	sub := rdb.Subscribe(ctx, threads.Channel)
	defer sub.Close()
	apply := func() {
		roots, err := store.Roots(ctx)
		if err != nil {
			log.Printf("threads: reading followed roots: %v", err)
			return
		}
		client.SetSubjects(roots)
	}
	apply()
	// go-redis PINGs a quiet subscription every 3 seconds by default: about
	// 29,000 commands a day per machine on a channel that rarely speaks.
	// A minute still notices a dead connection, and the tick below covers
	// anything missed meanwhile.
	msgs := sub.Channel(redis.WithChannelHealthCheckInterval(time.Minute))
	tick := time.NewTicker(threadSyncEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-msgs:
			apply()
		case <-tick.C:
			apply()
		}
	}
}

// sweepThreads unfollows quiet threads, one machine at a time.
func sweepThreads(rdb *redis.Client, store *threads.Store) {
	ctx := context.Background()
	token := strconv.FormatInt(time.Now().UnixNano(), 36) + os.Getenv("FLY_MACHINE_ID")
	if !rdb.SetNX(ctx, "thread_sweep", token, 10*time.Minute).Val() {
		return
	}
	defer releaseScript.Run(ctx, rdb, []string{"thread_sweep"}, token)
	if n, err := store.Sweep(ctx); err != nil {
		log.Printf("threads: sweep: %v", err)
	} else if n > 0 {
		log.Printf("threads: unfollowed %d quiet threads", n)
	}
}

// threadDeps serve the thread endpoints.
type threadDeps struct {
	store *threads.Store
	fetch media.Fetch
}

type threadView struct {
	threads.Follow
	Silenced bool `json:"silenced,omitempty"`
}

// POST /threads/follow {uri}: follow the thread uri is in, from uri.
// POST /threads/silence {uri}: stop, and keep auto-follow from adding it.
// GET /threads: what you follow, most recently active first.
// GET/PUT /threads/settings: the auto-follow switches.
func (d threadDeps) routes() (follow, silence, list, getSettings, putSettings http.HandlerFunc) {
	follow = func(w http.ResponseWriter, r *http.Request) {
		did, uri, ok := d.request(w, r)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		rec, err := d.fetch(ctx, uri)
		switch {
		case err != nil:
			threadError(w, http.StatusBadGateway, "couldn't read that post; try again")
			return
		case rec == nil:
			threadError(w, http.StatusNotFound, "that post is gone")
			return
		}
		root := threads.RootOf(uri, rec)
		title := media.Text(rec)
		if root != uri {
			title = ""
			if rr, err := d.fetch(ctx, root); err == nil && rr != nil {
				title = media.Text(rr)
			}
		}
		if _, err := d.store.Follow(r.Context(), did, root, uri, threads.Manual, shorten(title, threadTitleLen)); err != nil {
			if errors.Is(err, threads.ErrFull) {
				threadError(w, http.StatusConflict, "you follow the most threads allowed; silence one first")
				return
			}
			threadError(w, http.StatusInternalServerError, "couldn't follow it")
			return
		}
		f, err := d.store.Get(r.Context(), did, root)
		if err != nil || f == nil {
			// Silenced or swept in between: say what's true now.
			threadError(w, http.StatusConflict, "it was unfollowed just now; try again")
			return
		}
		writeJSON(w, threadView{Follow: *f})
	}
	silence = func(w http.ResponseWriter, r *http.Request) {
		did, uri, ok := d.request(w, r)
		if !ok {
			return
		}
		root := uri
		// Any post in the thread will do: find its root, unless it's one
		// of the followed roots already.
		if f, _ := d.store.Get(r.Context(), did, uri); f == nil {
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			rec, err := d.fetch(ctx, uri)
			cancel()
			if err != nil {
				threadError(w, http.StatusBadGateway, "couldn't read that post; try again")
				return
			}
			if rec == nil {
				// Gone, and not a thread you follow: nothing to silence.
				threadError(w, http.StatusNotFound, "that post is gone")
				return
			}
			root = threads.RootOf(uri, rec)
		}
		if err := d.store.Silence(r.Context(), did, root); err != nil {
			threadError(w, http.StatusInternalServerError, "couldn't silence it")
			return
		}
		writeJSON(w, map[string]interface{}{"root": root, "silenced": true})
	}
	list = func(w http.ResponseWriter, r *http.Request) {
		did := handlers.AuthedDID(r)
		if did == "" {
			threadError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		follows, err := d.store.List(r.Context(), did)
		if err != nil {
			threadError(w, http.StatusInternalServerError, "couldn't read your threads")
			return
		}
		writeJSON(w, map[string]interface{}{"threads": follows, "max": threads.Max})
	}
	getSettings = func(w http.ResponseWriter, r *http.Request) {
		did := handlers.AuthedDID(r)
		if did == "" {
			threadError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		st, err := d.store.GetSettings(r.Context(), did)
		if err != nil {
			threadError(w, http.StatusInternalServerError, "couldn't read your settings")
			return
		}
		writeJSON(w, st)
	}
	putSettings = func(w http.ResponseWriter, r *http.Request) {
		did := handlers.AuthedDID(r)
		if did == "" {
			threadError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		var st threads.Settings
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&st); err != nil {
			threadError(w, http.StatusBadRequest, "invalid body")
			return
		}
		if err := d.store.PutSettings(r.Context(), did, st); err != nil {
			threadError(w, http.StatusInternalServerError, "couldn't save your settings")
			return
		}
		writeJSON(w, st)
	}
	return
}

// request reads the caller and a Bluesky post uri from the body.
func (d threadDeps) request(w http.ResponseWriter, r *http.Request) (did, uri string, ok bool) {
	did = handlers.AuthedDID(r)
	if did == "" {
		threadError(w, http.StatusUnauthorized, "authentication required")
		return "", "", false
	}
	var req struct {
		URI string `json:"uri"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil ||
		!strings.HasPrefix(req.URI, "at://") || !strings.Contains(req.URI, "/app.bsky.feed.post/") {
		threadError(w, http.StatusBadRequest, "uri must be a Bluesky post's at-uri")
		return "", "", false
	}
	return did, req.URI, true
}

func threadError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
