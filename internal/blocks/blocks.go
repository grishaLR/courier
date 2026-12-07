// Package blocks keeps the accounts each Courier user has blocked on
// Bluesky, so notifications from them are dropped on every app.
//
// Blocks are public app.bsky.graph.block records in the user's repo. A user's
// list is loaded from their PDS the first time it is needed and again each
// day (catching anything missed while Courier was down); Jetstream block
// events keep it current in between.
//
// Until a user's list has loaded once (their PDS unreachable, or the first
// load still running), an account not known to be blocked is checked with
// microcosm's Constellation, which indexes block records by subject. If
// that fails too, the notification goes through.
package blocks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/grishalr/courier-social/internal/svc"
	"github.com/redis/go-redis/v9"
)

// Collection is the block record type.
const Collection = "app.bsky.graph.block"

const (
	reloadAfter = 24 * time.Hour
	// knownFor is how long a loaded list is trusted while reloads fail;
	// Jetstream events keep it current meanwhile.
	knownFor = 30 * 24 * time.Hour
	// pairTTL is how long Constellation's "not blocked" for one pair is
	// kept. ("Blocked" goes into the list, where an unblock removes it.)
	pairTTL  = time.Hour
	pageSize = 100
	maxPages = 100 // 10,000 blocks
)

// PDSResolver finds a DID's PDS endpoint ("" when it can't).
type PDSResolver func(ctx context.Context, did string) string

type Store struct {
	rdb        *redis.Client
	resolvePDS PDSResolver
	http       *http.Client
	loading    sync.Map // did → struct{}: loads in flight on this machine
	wg         sync.WaitGroup

	sc            *svc.Client
	constellation string // "" turns the fallback off
}

// UseConstellation turns on the Constellation fallback for users whose
// list hasn't loaded.
func (s *Store) UseConstellation(sc *svc.Client, baseURL string) {
	s.sc, s.constellation = sc, strings.TrimRight(baseURL, "/")
}

func New(rdb *redis.Client, resolvePDS PDSResolver, client *http.Client) *Store {
	return &Store{rdb: rdb, resolvePDS: resolvePDS, http: client}
}

// Keys returns every key that holds a user's block data, for deletion when
// they sign out.
func Keys(did string) []string {
	return []string{subjectsKey(did), rkeysKey(did), loadedKey(did), knownKey(did)}
}

func subjectsKey(did string) string     { return "blocked:" + did }       // set of blocked DIDs
func rkeysKey(did string) string        { return "block_rkeys:" + did }   // hash rkey → blocked DID
func loadedKey(did string) string       { return "blocks_loaded:" + did } // set while the list is fresh
func knownKey(did string) string        { return "blocks_known:" + did }  // set once a load has succeeded
func pairKey(user, actor string) string { return "block_cx:" + user + ":" + actor }

// ErrLoading means another load of the list (here or on another machine)
// is running, or a failed one is waiting to be retried: nothing was loaded.
var ErrLoading = errors.New("blocks: a load is already running")

// Wait waits for background loads (tests, shutdown).
func (s *Store) Wait() { s.wg.Wait() }

// Blocked reports whether user has blocked actor. A list that isn't loaded
// yet (or is due for a reload) starts loading in the background; until it
// arrives, what is already known is used, and if the list has never loaded,
// Constellation is asked about this one account.
func (s *Store) Blocked(ctx context.Context, user, actor string) bool {
	pipe := s.rdb.Pipeline()
	loaded := pipe.Get(ctx, loadedKey(user)) // "1", or "loading" while a load runs
	known := pipe.Exists(ctx, knownKey(user))
	member := pipe.SIsMember(ctx, subjectsKey(user), actor)
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return false
	}
	if loaded.Val() == "" {
		s.LoadAsync(user)
	}
	if member.Val() {
		return true
	}
	if known.Val() == 0 && loaded.Val() == "1" {
		// Loaded before blocks_known existed: mark it, so a failing
		// reload later still trusts the list.
		s.rdb.Set(ctx, knownKey(user), "1", knownFor)
		return false
	}
	if known.Val() == 0 {
		return s.blockedPerConstellation(ctx, user, actor)
	}
	return false
}

// blockedPerConstellation asks Constellation whether user has a block
// record naming actor. A block found goes into the user's list, so a
// Jetstream unblock removes it at once; "not blocked" is cached for an
// hour (a new block meanwhile reaches the list from Jetstream). Any
// failure means not blocked. The shared client's 1s limit for
// Constellation bounds the wait, and a hang opens its breaker.
func (s *Store) blockedPerConstellation(ctx context.Context, user, actor string) bool {
	if s.constellation == "" || s.sc == nil {
		return false
	}
	if s.rdb.Exists(ctx, pairKey(user, actor)).Val() > 0 {
		return false
	}
	u := s.constellation + "/xrpc/blue.microcosm.links.getBacklinks?" + url.Values{
		"subject": {actor}, "source": {Collection + ":subject"}, "did": {user}, "limit": {"1"},
	}.Encode()
	var out struct {
		Total   int `json:"total"`
		Records []struct {
			Rkey string `json:"rkey"`
		} `json:"records"`
	}
	if err := s.sc.GetJSON(ctx, svc.Constellation, u, &out); err != nil {
		log.Printf("blocks: constellation %s → %s: %v", user, actor, err)
		return false
	}
	wctx := context.WithoutCancel(ctx)
	if out.Total == 0 || len(out.Records) == 0 || out.Records[0].Rkey == "" {
		s.rdb.Set(wctx, pairKey(user, actor), "0", pairTTL)
		return false
	}
	pipe := s.rdb.TxPipeline()
	pipe.HSet(wctx, rkeysKey(user), out.Records[0].Rkey, actor)
	pipe.SAdd(wctx, subjectsKey(user), actor)
	if _, err := pipe.Exec(wctx); err != nil {
		log.Printf("blocks: save %s: %v", user, err)
	}
	return true
}

// Created records a new block by user (from a Jetstream create event).
func (s *Store) Created(ctx context.Context, user, rkey string, record json.RawMessage) {
	subject := subjectOf(record)
	if subject == "" || rkey == "" {
		return
	}
	pipe := s.rdb.TxPipeline()
	pipe.HSet(ctx, rkeysKey(user), rkey, subject)
	pipe.SAdd(ctx, subjectsKey(user), subject)
	if _, err := pipe.Exec(ctx); err != nil {
		log.Printf("blocks: save %s: %v", user, err)
	}
}

// Deleted removes a block by user (from a Jetstream delete event, which
// carries only the record key).
func (s *Store) Deleted(ctx context.Context, user, rkey string) {
	if err := deleteScript.Run(ctx, s.rdb, []string{rkeysKey(user), subjectsKey(user)}, rkey).Err(); err != nil && err != redis.Nil {
		log.Printf("blocks: delete %s: %v", user, err)
	}
}

// Unblocks the subject only if no other block record names it (a user can
// end up with two blocks of the same account).
var deleteScript = redis.NewScript(`
local subject = redis.call('HGET', KEYS[1], ARGV[1])
if not subject then return 0 end
redis.call('HDEL', KEYS[1], ARGV[1])
for _, v in ipairs(redis.call('HVALS', KEYS[1])) do
	if v == subject then return 0 end
end
redis.call('SREM', KEYS[2], subject)
return 1
`)

// LoadAsync reloads user's blocks from their PDS in the background, unless
// a load is already running on this machine.
func (s *Store) LoadAsync(user string) {
	if _, busy := s.loading.LoadOrStore(user, struct{}{}); busy {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.loading.Delete(user)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := s.Load(ctx, user); err != nil && !errors.Is(err, ErrLoading) {
			log.Printf("blocks: load %s: %v", user, err)
		}
	}()
}

// Load replaces user's blocks with the ones in their repo.
func (s *Store) Load(ctx context.Context, user string) error {
	// Hold off other machines (and retries) while this one loads; a failed
	// load is retried after a few minutes rather than on every notification.
	ok, err := s.rdb.SetNX(ctx, loadedKey(user), "loading", 5*time.Minute).Result()
	if err != nil {
		return err
	}
	if !ok {
		return ErrLoading
	}
	pds := s.resolvePDS(ctx, user)
	if pds == "" {
		return fmt.Errorf("no PDS")
	}
	rkeys := map[string]any{}
	subjects := map[string]struct{}{}
	cursor := ""
	for page := 0; page < maxPages; page++ {
		recs, next, err := s.listPage(ctx, pds, user, cursor)
		if err != nil {
			return err
		}
		for _, r := range recs {
			rkey := r.URI[strings.LastIndex(r.URI, "/")+1:]
			if subject := subjectOf(r.Value); subject != "" && rkey != "" {
				rkeys[rkey] = subject
				subjects[subject] = struct{}{}
			}
		}
		if next == "" || len(recs) == 0 {
			break
		}
		cursor = next
	}

	pipe := s.rdb.TxPipeline()
	pipe.Del(ctx, rkeysKey(user), subjectsKey(user))
	if len(rkeys) > 0 {
		pipe.HSet(ctx, rkeysKey(user), rkeys)
		members := make([]any, 0, len(subjects))
		for d := range subjects {
			members = append(members, d)
		}
		pipe.SAdd(ctx, subjectsKey(user), members...)
	}
	pipe.Set(ctx, loadedKey(user), "1", reloadAfter)
	pipe.Set(ctx, knownKey(user), "1", knownFor)
	_, err = pipe.Exec(ctx)
	if err == nil {
		log.Printf("blocks: loaded %d for %s", len(subjects), user)
	}
	return err
}

type record struct {
	URI   string          `json:"uri"`
	Value json.RawMessage `json:"value"`
}

func (s *Store) listPage(ctx context.Context, pds, did, cursor string) ([]record, string, error) {
	q := url.Values{"repo": {did}, "collection": {Collection}, "limit": {fmt.Sprint(pageSize)}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(pds, "/")+"/xrpc/com.atproto.repo.listRecords?"+q.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("listRecords: %s", resp.Status)
	}
	var out struct {
		Records []record `json:"records"`
		Cursor  string   `json:"cursor"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, "", err
	}
	return out.Records, out.Cursor, nil
}

func subjectOf(record json.RawMessage) string {
	var r struct {
		Subject string `json:"subject"`
	}
	if json.Unmarshal(record, &r) != nil || !strings.HasPrefix(r.Subject, "did:") {
		return ""
	}
	return r.Subject
}
