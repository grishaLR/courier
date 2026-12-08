// Package aliases knows the other DIDs a user owns. A Tangled repo has its
// own did:plc, and stars, issues and pull requests can name the repo by
// it; the owner's own records declare it (sh.tangled.repo's repoDid,
// org.tangled.repo.declaration's repo). Which records declare aliases comes
// from the catalog ("collection:path" alias sources).
//
// Each alias maps to its owner and to the record that declares it, which
// stands in as the notification's subject (the repo).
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
}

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

// Run resyncs every minute until ctx is done.
func (s *Store) Run(ctx context.Context) {
	t := time.NewTicker(resyncEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Resync(ctx); err != nil {
				log.Printf("aliases: resync: %v", err)
			}
		}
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

// Created records an alias declared by a record owner just wrote.
func (s *Store) Created(ctx context.Context, owner, collection, rkey string, record json.RawMessage) {
	path, ok := s.sources[collection]
	if !ok {
		return
	}
	uri := fmt.Sprintf("at://%s/%s/%s", owner, collection, rkey)
	for _, alias := range classifier.ValuesAt(record, path) {
		if !strings.HasPrefix(alias, "did:") || alias == owner {
			continue
		}
		if err := s.put(ctx, alias, Alias{Owner: owner, Record: uri}); err != nil {
			log.Printf("aliases: %s for %s: %v", alias, owner, err)
		}
	}
}

// Deleted forgets the alias a deleted record declared.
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

// put claims alias for a.Owner. An alias someone else already declared
// stays theirs: the first to declare a repo DID owns it.
func (s *Store) put(ctx context.Context, alias string, a Alias) error {
	data, _ := json.Marshal(a)
	if cur, err := s.rdb.HGet(ctx, allKey, alias).Result(); err == nil {
		var prev Alias
		if json.Unmarshal([]byte(cur), &prev) == nil && prev.Owner != a.Owner {
			return fmt.Errorf("already %s's", prev.Owner)
		}
	}
	pipe := s.rdb.TxPipeline()
	pipe.HSet(ctx, allKey, alias, data)
	pipe.HSet(ctx, ofKey(a.Owner), a.Record, alias)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	prev := map[string]Alias{}
	if old, ok := s.byAlias[alias]; ok {
		prev[alias] = old
	}
	s.byAlias[alias] = a
	s.mu.Unlock()
	s.changed(prev, map[string]Alias{alias: a})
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
				for _, alias := range classifier.ValuesAt(r.Value, path) {
					if strings.HasPrefix(alias, "did:") && alias != owner {
						found[r.URI] = alias
					}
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
