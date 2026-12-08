// Package threads keeps the threads people follow: which replies further
// down a conversation should notify them.
//
// A follow is a thread (its root post) and one or more anchors: the posts
// someone followed from. A reply notifies them when an anchor is above it
// in the thread: their branch, not the whole conversation.
package threads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// Max is how many threads one account follows.
	Max = 50
	// Quiet is how long a thread may go without a reply in someone's
	// branch before it's unfollowed on its own.
	Quiet = 14 * 24 * time.Hour
	// maxAnchors per thread per account: each reply someone follows from.
	maxAnchors = 20

	// RootsKey is the set of every followed root, across accounts: what
	// the thread stream subscribes to.
	RootsKey = "thread_roots"
	// Channel announces changes to RootsKey ("add <root>", "remove <root>").
	Channel  = "thread_roots:changes"
	usersKey = "thread_users" // accounts following any thread, for the sweep
)

// How someone came to follow a thread.
const (
	Manual  = "manual"
	Started = "started" // auto-follow: a thread they started
	Replied = "replied" // auto-follow: a thread they replied in
)

// ErrFull: following by hand at the cap. The person silences one first.
var ErrFull = errors.New("following the most threads allowed")

// Follow is one followed thread.
type Follow struct {
	Root         string    `json:"root"`
	Anchors      []string  `json:"anchors"`
	How          string    `json:"how"`
	Title        string    `json:"title,omitempty"` // the root's text, short
	FollowedAt   time.Time `json:"followedAt"`
	LastActivity time.Time `json:"lastActivity"` // last reply in their branch, or the follow
}

// Settings are the auto-follow switches; both off unless turned on.
type Settings struct {
	Started bool `json:"followThreadsIStart"`
	Replied bool `json:"followThreadsIReplyIn"`
}

// Store reads and writes follows in Redis.
type Store struct {
	rdb *redis.Client
	now func() time.Time
}

func New(rdb *redis.Client) *Store { return &Store{rdb: rdb, now: time.Now} }

func listKey(did string) string         { return "threads:" + did }
func followKey(did, root string) string { return "thread:" + did + ":" + root }
func followersKey(root string) string   { return "thread_followers:" + root }
func silencedKey(did string) string     { return "threads_silenced:" + did }
func settingsKey(did string) string     { return "thread_settings:" + did }
func ts(t time.Time) float64            { return float64(t.Unix()) }
func fromTS(s string) time.Time         { n, _ := strconv.ParseInt(s, 10, 64); return time.Unix(n, 0) }
func unixString(t time.Time) string     { return strconv.FormatInt(t.Unix(), 10) }

// Follow adds anchor to did's follow of root, following it if needed.
// The cap is checked before writing, not atomically: two follows at the
// same moment can take an account one or two past Max, which is harmless.
// title is kept from the first follow. A thread someone silenced is
// followed again only by hand. At the cap, a manual follow fails with
// ErrFull and an automatic one makes room by dropping the quietest
// automatic follow (or does nothing, when every follow is manual).
// added reports whether root is newly followed.
func (s *Store) Follow(ctx context.Context, did, root, anchor, how, title string) (added bool, err error) {
	if how != Manual {
		silenced, err := s.rdb.SIsMember(ctx, silencedKey(did), root).Result()
		if err != nil || silenced {
			return false, err
		}
	}
	f, err := s.Get(ctx, did, root)
	if err != nil {
		return false, err
	}
	now := s.now()
	if f == nil {
		n, err := s.rdb.ZCard(ctx, listKey(did)).Result()
		if err != nil {
			return false, err
		}
		if n >= Max {
			if how == Manual {
				return false, ErrFull
			}
			dropped, err := s.dropQuietestAuto(ctx, did)
			if err != nil || !dropped {
				return false, err
			}
		}
		f = &Follow{Root: root, How: how, Title: title, FollowedAt: now, LastActivity: now}
		added = true
	}
	if !contains(f.Anchors, anchor) {
		f.Anchors = append(f.Anchors, anchor)
		if len(f.Anchors) > maxAnchors {
			f.Anchors = f.Anchors[len(f.Anchors)-maxAnchors:]
		}
	}
	if how == Manual {
		f.How = Manual // a manual follow is never dropped for an automatic one
	}
	anchors, _ := json.Marshal(f.Anchors)
	pipe := s.rdb.TxPipeline()
	pipe.HSet(ctx, followKey(did, root), map[string]interface{}{
		"anchors":      string(anchors),
		"how":          f.How,
		"title":        f.Title,
		"followedAt":   unixString(f.FollowedAt),
		"lastActivity": unixString(f.LastActivity),
	})
	pipe.ZAdd(ctx, listKey(did), redis.Z{Score: ts(f.LastActivity), Member: root})
	pipe.SAdd(ctx, followersKey(root), did)
	pipe.SAdd(ctx, RootsKey, root)
	pipe.SAdd(ctx, usersKey, did)
	if how == Manual {
		pipe.SRem(ctx, silencedKey(did), root)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return false, err
	}
	if added {
		s.rdb.Publish(ctx, Channel, "add "+root)
	}
	return added, nil
}

// Silence unfollows root for did and keeps automatic follows from adding
// it back.
func (s *Store) Silence(ctx context.Context, did, root string) error {
	if err := s.rdb.SAdd(ctx, silencedKey(did), root).Err(); err != nil {
		return err
	}
	return s.Unfollow(ctx, did, root)
}

// unfollowScript forgets one follow and, in the same step, the root when
// no one follows it any more: a follow arriving in between can't leave a
// followed root off the stream.
var unfollowScript = redis.NewScript(`
redis.call('DEL', KEYS[1])
redis.call('ZREM', KEYS[2], ARGV[1])
redis.call('SREM', KEYS[3], ARGV[2])
if redis.call('SCARD', KEYS[3]) == 0 then
  return redis.call('SREM', KEYS[4], ARGV[1])
end
return 0
`)

// Unfollow forgets did's follow of root, and the root itself when no one
// follows it any more.
func (s *Store) Unfollow(ctx context.Context, did, root string) error {
	gone, err := unfollowScript.Run(ctx, s.rdb,
		[]string{followKey(did, root), listKey(did), followersKey(root), RootsKey}, root, did).Int()
	if err != nil {
		return err
	}
	if gone == 1 {
		s.rdb.Publish(ctx, Channel, "remove "+root)
	}
	return nil
}

// Get returns did's follow of root, or nil.
func (s *Store) Get(ctx context.Context, did, root string) (*Follow, error) {
	h, err := s.rdb.HGetAll(ctx, followKey(did, root)).Result()
	if err != nil || len(h) == 0 {
		return nil, err
	}
	f := &Follow{Root: root, How: h["how"], Title: h["title"],
		FollowedAt: fromTS(h["followedAt"]), LastActivity: fromTS(h["lastActivity"])}
	json.Unmarshal([]byte(h["anchors"]), &f.Anchors)
	return f, nil
}

// List returns did's follows, most recently active first.
func (s *Store) List(ctx context.Context, did string) ([]Follow, error) {
	roots, err := s.rdb.ZRevRange(ctx, listKey(did), 0, -1).Result()
	if err != nil {
		return nil, err
	}
	out := make([]Follow, 0, len(roots))
	for _, r := range roots {
		if f, err := s.Get(ctx, did, r); err == nil && f != nil {
			out = append(out, *f)
		}
	}
	return out, nil
}

// Followers returns who follows root.
func (s *Store) Followers(ctx context.Context, root string) ([]string, error) {
	return s.rdb.SMembers(ctx, followersKey(root)).Result()
}

// Roots returns every followed root.
func (s *Store) Roots(ctx context.Context) ([]string, error) {
	roots, err := s.rdb.SMembers(ctx, RootsKey).Result()
	sort.Strings(roots)
	return roots, err
}

// Touch records a reply in did's branch of root, which keeps it followed.
func (s *Store) Touch(ctx context.Context, did, root string) error {
	now := s.now()
	pipe := s.rdb.TxPipeline()
	pipe.ZAddXX(ctx, listKey(did), redis.Z{Score: ts(now), Member: root})
	pipe.HSet(ctx, followKey(did, root), "lastActivity", unixString(now))
	_, err := pipe.Exec(ctx)
	return err
}

// Silenced reports whether did silenced root.
func (s *Store) Silenced(ctx context.Context, did, root string) (bool, error) {
	return s.rdb.SIsMember(ctx, silencedKey(did), root).Result()
}

// GetSettings returns did's auto-follow switches.
func (s *Store) GetSettings(ctx context.Context, did string) (Settings, error) {
	h, err := s.rdb.HGetAll(ctx, settingsKey(did)).Result()
	return Settings{Started: h["started"] == "1", Replied: h["replied"] == "1"}, err
}

// PutSettings saves did's auto-follow switches.
func (s *Store) PutSettings(ctx context.Context, did string, st Settings) error {
	b := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	return s.rdb.HSet(ctx, settingsKey(did), "started", b(st.Started), "replied", b(st.Replied)).Err()
}

// Forget removes everything kept for did (signing out).
func (s *Store) Forget(ctx context.Context, did string) error {
	roots, err := s.rdb.ZRange(ctx, listKey(did), 0, -1).Result()
	if err != nil {
		return err
	}
	for _, r := range roots {
		if err := s.Unfollow(ctx, did, r); err != nil {
			return err
		}
	}
	return s.rdb.Del(ctx, listKey(did), silencedKey(did), settingsKey(did)).Err()
}

// Sweep unfollows every thread quiet for longer than Quiet, and forgets
// accounts that follow none. It returns how many it unfollowed.
func (s *Store) Sweep(ctx context.Context) (int, error) {
	users, err := s.rdb.SMembers(ctx, usersKey).Result()
	if err != nil {
		return 0, err
	}
	cutoff := ts(s.now().Add(-Quiet))
	removed := 0
	for _, did := range users {
		if ctx.Err() != nil {
			return removed, ctx.Err()
		}
		quiet, err := s.rdb.ZRangeByScore(ctx, listKey(did), &redis.ZRangeBy{Min: "-inf", Max: fmt.Sprint(cutoff)}).Result()
		if err != nil {
			return removed, err
		}
		for _, root := range quiet {
			if err := s.Unfollow(ctx, did, root); err != nil {
				return removed, err
			}
			removed++
		}
		if n, err := s.rdb.ZCard(ctx, listKey(did)).Result(); err == nil && n == 0 {
			s.rdb.SRem(ctx, usersKey, did)
		}
	}
	return removed, nil
}

// dropQuietestAuto unfollows did's automatic follow that's been quiet
// longest; false when every follow is manual.
func (s *Store) dropQuietestAuto(ctx context.Context, did string) (bool, error) {
	roots, err := s.rdb.ZRange(ctx, listKey(did), 0, -1).Result() // quietest first
	if err != nil {
		return false, err
	}
	for _, r := range roots {
		how, err := s.rdb.HGet(ctx, followKey(did, r), "how").Result()
		if err != nil && err != redis.Nil {
			return false, err
		}
		if how != Manual {
			return true, s.Unfollow(ctx, did, r)
		}
	}
	return false, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
