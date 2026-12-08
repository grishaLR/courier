// Package aliases knows the other DIDs a user owns. A Tangled repo has its
// own did:plc, and stars, issues and pull requests can name the repo by
// it; the owner's own records declare it (sh.tangled.repo's repoDid,
// org.tangled.repo.declaration's repo). Which records declare aliases comes
// from the catalog ("collection:path" alias sources).
//
// Each alias maps to its owner and to the record that declares it, which
// stands in as the notification's subject (the repo).
//
// Anyone can write a record declaring any DID, so a claim is checked: a
// Tangled repo's own manifest (org.tangled.repo.manifest/self, served by
// its knot) names its owner. A repo without one (older knots) is taken on
// trust, but only until someone else claims it and the first owner's
// record no longer declares it.
package aliases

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

	"github.com/grishalr/courier-social/internal/classifier"
	"github.com/redis/go-redis/v9"
)

const (
	allKey      = "aliases"       // hash: alias → Alias (JSON)
	pageSize    = 100             // listRecords page
	maxPages    = 20              // per collection: 2000 repos
	reloadAfter = 24 * time.Hour  // a user's aliases are reloaded from their PDS
	lockFor     = 5 * time.Minute // one machine loads a user at a time
	resyncEvery = time.Minute     // memory ← Redis, for other machines' changes
	sweepEvery  = time.Hour       // reload users not loaded in the last day
	loadTimeout = 2 * time.Minute
)

func ofKey(owner string) string     { return "aliases:of:" + owner } // hash: record URI → alias
func loadedKey(owner string) string { return "aliases:loaded:" + owner }

// ErrLoading means another load of this user is under way (or failed lately).
var ErrLoading = errors.New("aliases: already loading")

// Alias is who owns an alias DID, and the record of theirs that declares it.
type Alias struct {
	Owner  string `json:"owner"`
	Record string `json:"record"`
	// Verified means the alias's own manifest names Owner.
	Verified bool `json:"verified,omitempty"`
}

// manifest is where an alias names its owner.
const (
	manifestCollection = "org.tangled.repo.manifest"
	manifestKey        = "self"
	manifestOwnerPath  = "declaration.owner"
)

// PDSResolver finds a DID's PDS.
type PDSResolver func(ctx context.Context, did string) string

type Store struct {
	rdb        *redis.Client
	resolvePDS PDSResolver
	http       *http.Client
	sources    map[string]string // collection → path

	mu      sync.RWMutex
	byAlias map[string]Alias

	// OnChange is told which aliases appeared and went away on this
	// machine (from a load here, a firehose event, or another machine's
	// change seen at resync), to update the Spacedust subscription.
	OnChange func(added, removed []string)

	loading sync.Map
	wg      sync.WaitGroup
}

// New takes the catalog's alias sources ("collection:path").
func New(rdb *redis.Client, resolvePDS PDSResolver, client *http.Client, sources []string) *Store {
	s := &Store{rdb: rdb, resolvePDS: resolvePDS, http: client, sources: map[string]string{}, byAlias: map[string]Alias{}}
	for _, src := range sources {
		if col, path, ok := strings.Cut(src, ":"); ok && col != "" && path != "" {
			s.sources[col] = path
		}
	}
	return s
}

// Collections are the collections that declare aliases, for the firehose.
func (s *Store) Collections() []string {
	out := make([]string, 0, len(s.sources))
	for c := range s.sources {
		out = append(out, c)
	}
	return out
}

// Declares reports whether records in collection declare aliases.
func (s *Store) Declares(collection string) bool {
	_, ok := s.sources[collection]
	return ok
}

// Owner says whose alias did is. Memory only: safe on the hot path.
func (s *Store) Owner(did string) (Alias, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.byAlias[did]
	return a, ok
}

// Of lists owner's aliases.
func (s *Store) Of(owner string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for alias, a := range s.byAlias {
		if a.Owner == owner {
			out = append(out, alias)
		}
	}
	return out
}

// All lists every known alias.
func (s *Store) All() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.byAlias))
	for alias := range s.byAlias {
		out = append(out, alias)
	}
	return out
}

// Resync replaces memory with Redis, which every machine writes to.
func (s *Store) Resync(ctx context.Context) error {
	all, err := s.rdb.HGetAll(ctx, allKey).Result()
	if err != nil {
		return err
	}
	next := make(map[string]Alias, len(all))
	for alias, raw := range all {
		var a Alias
		if json.Unmarshal([]byte(raw), &a) == nil && a.Owner != "" {
			next[alias] = a
		}
	}
	s.mu.Lock()
	prev := s.byAlias
	s.byAlias = next
	s.mu.Unlock()
	s.changed(prev, next)
	return nil
}

// Run resyncs every minute and, every hour (and at once), reloads each
// watched user whose aliases weren't loaded in the last day, one at a
// time, until ctx is done.
func (s *Store) Run(ctx context.Context, watched func() []string) {
	resync := time.NewTicker(resyncEvery)
	defer resync.Stop()
	sweep := time.NewTicker(sweepEvery)
	defer sweep.Stop()
	s.sweep(ctx, watched)
	for {
		select {
		case <-ctx.Done():
			return
		case <-resync.C:
			if err := s.Resync(ctx); err != nil {
				log.Printf("aliases: resync: %v", err)
			}
		case <-sweep.C:
			s.sweep(ctx, watched)
		}
	}
}

func (s *Store) sweep(ctx context.Context, watched func() []string) {
	if len(s.sources) == 0 || watched == nil {
		return
	}
	for _, owner := range watched() {
		if ctx.Err() != nil {
			return
		}
		lctx, cancel := context.WithTimeout(ctx, loadTimeout)
		if err := s.Load(lctx, owner); err != nil && !errors.Is(err, ErrLoading) {
			log.Printf("aliases: load %s: %v", owner, err)
		}
		cancel()
	}
}

func (s *Store) changed(prev, next map[string]Alias) {
	if s.OnChange == nil {
		return
	}
	var added, removed []string
	for a := range next {
		if _, ok := prev[a]; !ok {
			added = append(added, a)
		}
	}
	for a := range prev {
		if _, ok := next[a]; !ok {
			removed = append(removed, a)
		}
	}
	if len(added) > 0 || len(removed) > 0 {
		s.OnChange(added, removed)
	}
}

// Written takes a record owner just created or updated: the alias it
// declares replaces the one it declared before (an existing repo given a
// DID, or a changed DID), and a record that no longer declares one drops it.
// Claims are checked over the network, so call it off the stream's goroutine
// (WrittenAsync).
func (s *Store) Written(ctx context.Context, owner, collection, rkey string, record json.RawMessage) {
	path, ok := s.sources[collection]
	if !ok {
		return
	}
	uri := fmt.Sprintf("at://%s/%s/%s", owner, collection, rkey)
	alias := declared(record, path, owner)
	if prev, err := s.rdb.HGet(ctx, ofKey(owner), uri).Result(); err == nil && prev != alias {
		if err := s.remove(ctx, owner, uri, prev); err != nil {
			log.Printf("aliases: forget %s for %s: %v", prev, owner, err)
		}
	}
	if alias == "" {
		return
	}
	if err := s.put(ctx, alias, Alias{Owner: owner, Record: uri}); err != nil {
		log.Printf("aliases: %s for %s: %v", alias, owner, err)
	}
}

// WrittenAsync runs Written in the background.
func (s *Store) WrittenAsync(owner, collection, rkey string, record json.RawMessage) {
	if !s.Declares(collection) {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.Written(ctx, owner, collection, rkey, record)
	}()
}

// declared is the alias a record declares, if any.
func declared(record json.RawMessage, path, owner string) string {
	for _, v := range classifier.ValuesAt(record, path) {
		if strings.HasPrefix(v, "did:") && v != owner {
			return v
		}
	}
	return ""
}

// Deleted forgets the alias a deleted record declared. It only touches
// Redis, so the stream can call it directly.
func (s *Store) Deleted(ctx context.Context, owner, collection, rkey string) {
	if !s.Declares(collection) {
		return
	}
	uri := fmt.Sprintf("at://%s/%s/%s", owner, collection, rkey)
	alias, err := s.rdb.HGet(ctx, ofKey(owner), uri).Result()
	if err != nil {
		return
	}
	if err := s.remove(ctx, owner, uri, alias); err != nil {
		log.Printf("aliases: forget %s for %s: %v", alias, owner, err)
	}
}

// Proof is what an alias's own manifest says about who owns it.
type Proof int

const (
	Unknown  Proof = iota // no manifest, or it couldn't be fetched
	Owns                  // the manifest names the claimant
	NotOwner              // the manifest names someone else
)

// verify reads alias's manifest from its own PDS (a Tangled knot).
func (s *Store) verify(ctx context.Context, alias, claimant string) Proof {
	pds := s.resolvePDS(ctx, alias)
	if pds == "" {
		return Unknown
	}
	rec, err := s.getRecord(ctx, pds, alias, manifestCollection, manifestKey)
	if err != nil || rec == nil {
		return Unknown
	}
	owners := classifier.ValuesAt(rec, manifestOwnerPath)
	if len(owners) == 0 {
		return Unknown
	}
	if owners[0] == claimant {
		return Owns
	}
	return NotOwner
}

// stillDeclares reports whether a's record still declares alias. Only a
// definite "no" (the record is gone or names another DID) says false.
func (s *Store) stillDeclares(ctx context.Context, alias string, a Alias) bool {
	parts := strings.SplitN(strings.TrimPrefix(a.Record, "at://"), "/", 3)
	if len(parts) != 3 {
		return false
	}
	path, ok := s.sources[parts[1]]
	if !ok {
		return false
	}
	pds := s.resolvePDS(ctx, a.Owner)
	if pds == "" {
		return true
	}
	rec, err := s.getRecord(ctx, pds, parts[0], parts[1], parts[2])
	if err != nil {
		return true // can't tell: keep it
	}
	return rec != nil && declared(rec, path, a.Owner) == alias
}

// put claims alias for a.Owner, if the alias's manifest doesn't name
// someone else. An alias another user holds stays theirs unless this claim
// is proven by the manifest, or theirs isn't and their record no longer
// declares it.
func (s *Store) put(ctx context.Context, alias string, a Alias) error {
	proof := s.verify(ctx, alias, a.Owner)
	if proof == NotOwner {
		return fmt.Errorf("its manifest names another owner")
	}
	a.Verified = proof == Owns
	var prev Alias
	hadPrev := false
	if cur, err := s.rdb.HGet(ctx, allKey, alias).Result(); err == nil && json.Unmarshal([]byte(cur), &prev) == nil {
		hadPrev = true
	}
	if hadPrev && prev.Owner != a.Owner && !a.Verified {
		if prev.Verified || s.stillDeclares(ctx, alias, prev) {
			return fmt.Errorf("already %s's", prev.Owner)
		}
	}
	data, _ := json.Marshal(a)
	pipe := s.rdb.TxPipeline()
	if hadPrev && prev.Owner != a.Owner {
		pipe.HDel(ctx, ofKey(prev.Owner), prev.Record)
	}
	pipe.HSet(ctx, allKey, alias, data)
	pipe.HSet(ctx, ofKey(a.Owner), a.Record, alias)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	before := map[string]Alias{}
	if old, ok := s.byAlias[alias]; ok {
		before[alias] = old
	}
	s.byAlias[alias] = a
	s.mu.Unlock()
	s.changed(before, map[string]Alias{alias: a})
	return nil
}

func (s *Store) remove(ctx context.Context, owner, uri, alias string) error {
	pipe := s.rdb.TxPipeline()
	pipe.HDel(ctx, ofKey(owner), uri)
	pipe.HDel(ctx, allKey, alias)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	old, had := s.byAlias[alias]
	delete(s.byAlias, alias)
	s.mu.Unlock()
	if had {
		s.changed(map[string]Alias{alias: old}, nil)
	}
	return nil
}

// LoadAsync loads owner's aliases from their PDS in the background, unless
// a load is running here or one finished within a day.
func (s *Store) LoadAsync(owner string) {
	if len(s.sources) == 0 {
		return
	}
	if _, busy := s.loading.LoadOrStore(owner, struct{}{}); busy {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.loading.Delete(owner)
		ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
		defer cancel()
		if err := s.Load(ctx, owner); err != nil && !errors.Is(err, ErrLoading) {
			log.Printf("aliases: load %s: %v", owner, err)
		}
	}()
}

// Wait waits for background loads (tests).
func (s *Store) Wait() { s.wg.Wait() }

// Load replaces owner's aliases with the ones their records declare.
func (s *Store) Load(ctx context.Context, owner string) error {
	ok, err := s.rdb.SetNX(ctx, loadedKey(owner), "loading", lockFor).Result()
	if err != nil {
		return err
	}
	if !ok {
		return ErrLoading
	}
	pds := s.resolvePDS(ctx, owner)
	if pds == "" {
		return fmt.Errorf("no PDS")
	}
	found := map[string]string{} // record URI → alias
	for collection, path := range s.sources {
		cursor := ""
		for page := 0; page < maxPages; page++ {
			recs, next, err := s.listPage(ctx, pds, owner, collection, cursor)
			if err != nil {
				return err
			}
			for _, r := range recs {
				if alias := declared(r.Value, path, owner); alias != "" {
					found[r.URI] = alias
				}
			}
			if next == "" || len(recs) == 0 {
				break
			}
			cursor = next
		}
	}
	had, err := s.rdb.HGetAll(ctx, ofKey(owner)).Result()
	if err != nil {
		return err
	}
	for uri, alias := range had {
		if found[uri] != alias {
			if err := s.remove(ctx, owner, uri, alias); err != nil {
				return err
			}
		}
	}
	for uri, alias := range found {
		if had[uri] == alias {
			continue
		}
		if err := s.put(ctx, alias, Alias{Owner: owner, Record: uri}); err != nil {
			log.Printf("aliases: %s for %s: %v", alias, owner, err)
		}
	}
	if err := s.rdb.Set(ctx, loadedKey(owner), "1", reloadAfter).Err(); err != nil {
		return err
	}
	log.Printf("aliases: %d for %s", len(found), owner)
	return nil
}

// getRecord fetches one record; nil, nil if it doesn't exist.
func (s *Store) getRecord(ctx context.Context, pds, did, collection, rkey string) (json.RawMessage, error) {
	q := url.Values{"repo": {did}, "collection": {collection}, "rkey": {rkey}}
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(pds, "/")+"/xrpc/com.atproto.repo.getRecord?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Value json.RawMessage `json:"value"`
		Error string          `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		if out.Error == "RecordNotFound" {
			return nil, nil
		}
		return nil, fmt.Errorf("getRecord: %s", resp.Status)
	}
	return out.Value, nil
}

type record struct {
	URI   string          `json:"uri"`
	Value json.RawMessage `json:"value"`
}

func (s *Store) listPage(ctx context.Context, pds, did, collection, cursor string) ([]record, string, error) {
	q := url.Values{"repo": {did}, "collection": {collection}, "limit": {fmt.Sprint(pageSize)}}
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
		return nil, "", fmt.Errorf("listRecords %s: %s", collection, resp.Status)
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
