package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Who a kind of Bluesky notification is let through from.
const (
	BlueskyEveryone = "all"
	BlueskyFollows  = "follows" // only people you follow
	BlueskyOff      = "off"
)

// BlueskyKinds are the kinds of Bluesky notification with a setting of
// their own, as in Bluesky's own settings: likes and reposts of your
// reposts apart from those of your posts.
var BlueskyKinds = []string{"like", "likeViaRepost", "repost", "repostViaRepost", "follow", "reply", "mention", "quote"}

func bskyPrefsKey(did string) string { return "bsky_prefs:" + did }

// blueskyDefault is a kind's setting before any is saved: the matching
// notification type's switch, on (everyone) or off.
func blueskyDefault(kind string, p Preferences) string {
	on := map[string]bool{
		"like": p.Likes, "likeViaRepost": p.Likes,
		"repost": p.Reposts, "repostViaRepost": p.Reposts,
		"follow": p.Follows, "reply": p.Replies, "mention": p.Mentions, "quote": p.Quotes,
	}[kind]
	if on {
		return BlueskyEveryone
	}
	return BlueskyOff
}

// BlueskyPrefs is each kind's setting: saved, or else following global's
// matching switch.
func (r *Registry) BlueskyPrefs(ctx context.Context, did string, global Preferences) (map[string]string, error) {
	saved := map[string]string{}
	raw, err := r.rdb.Get(ctx, bskyPrefsKey(did)).Bytes()
	switch {
	case err == redis.Nil:
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(raw, &saved); err != nil {
			return nil, err
		}
	}
	out := make(map[string]string, len(BlueskyKinds))
	for _, k := range BlueskyKinds {
		if v, ok := saved[k]; ok && validBlueskyLevel(v) {
			out[k] = v
		} else {
			out[k] = blueskyDefault(k, global)
		}
	}
	return out, nil
}

// ErrBadBlueskyPref is a setting that isn't one: an unknown kind, or a
// value other than everyone, follows or off.
var ErrBadBlueskyPref = errors.New("bad Bluesky setting")

// setBlueskyPrefsScript merges the changes into the saved settings in one
// step. With none saved yet it starts from the defaults (ARGV[2]: every
// kind as it was shown), so the switches no longer move any of them; two
// first saves at once can't lose each other's change.
var setBlueskyPrefsScript = redis.NewScript(`
local cur = nil
local raw = redis.call('GET', KEYS[1])
if raw then cur = cjson.decode(raw) end
if type(cur) ~= 'table' then cur = cjson.decode(ARGV[2]) end
for k, v in pairs(cjson.decode(ARGV[1])) do cur[k] = v end
redis.call('SET', KEYS[1], cjson.encode(cur), 'EX', ARGV[3])
return 1
`)

// SetBlueskyPrefs saves the kinds given, keeping the rest. The first save
// stores every kind (the others as they were shown, from global), so from
// then on the notification types' switches no longer move Bluesky's.
func (r *Registry) SetBlueskyPrefs(ctx context.Context, did string, changes map[string]string, global Preferences) error {
	for k, v := range changes {
		if !isBlueskyKind(k) || !validBlueskyLevel(v) {
			return fmt.Errorf("%w: %q: %q", ErrBadBlueskyPref, k, v)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	defaults := make(map[string]string, len(BlueskyKinds))
	for _, k := range BlueskyKinds {
		defaults[k] = blueskyDefault(k, global)
	}
	data, _ := json.Marshal(changes)
	def, _ := json.Marshal(defaults)
	return setBlueskyPrefsScript.Run(ctx, r.rdb, []string{bskyPrefsKey(did)},
		string(data), string(def), int(userPrefsTTL/time.Second)).Err()
}

func isBlueskyKind(k string) bool {
	for _, b := range BlueskyKinds {
		if b == k {
			return true
		}
	}
	return false
}

func validBlueskyLevel(v string) bool {
	return v == BlueskyEveryone || v == BlueskyFollows || v == BlueskyOff
}
