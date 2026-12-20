package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/grishalr/courier-social/internal/blocks"
	"github.com/grishalr/courier-social/internal/push"
	"github.com/redis/go-redis/v9"
)

// User is an account. Where its pushes go is its devices (see Devices).
type User struct {
	DID         string      `json:"did"`
	Handle      string      `json:"handle"`
	Preferences Preferences `json:"preferences"`
	// KeepPreferences: a sign-in that sent no preferences. Register then
	// keeps the stored ones, writing Preferences only for a new account.
	KeepPreferences bool `json:"-"`
}

type Preferences struct {
	Likes    bool `json:"likes"`
	Replies  bool `json:"replies"`
	Reposts  bool `json:"reposts"`
	Follows  bool `json:"follows"`
	Mentions bool `json:"mentions"`
	Quotes   bool `json:"quotes"`
	Generic  bool `json:"generic"`
}

func DefaultPreferences() Preferences {
	return Preferences{
		Likes:    true,
		Replies:  true,
		Reposts:  true,
		Follows:  true,
		Mentions: true,
		Quotes:   true,
		Generic:  true,
	}
}

type Registry struct {
	rdb *redis.Client
}

func appPrefsKey(did string) string      { return "app_prefs:" + did }
func preferredAppsKey(did string) string { return "preferred_apps:" + did }
func pinnedAppsKey(did string) string    { return "pinned_apps:" + did }
func userCatalogKey(did string) string   { return "user_catalog:" + did }

// tokenKey indexes a device token to the accounts it receives pushes for:
// a set, since one phone can be signed in to many accounts.
func tokenKey(token string) string { return "token_dids:" + token }

// legacyTokenKey is the old one-account index (a string), still read and
// cleaned up until its entries expire.
func legacyTokenKey(token string) string { return "token:" + token }

const userPrefsTTL = 365 * 24 * time.Hour
const tokenTTL = 60 * 24 * time.Hour

// SaveUserCatalog stores the user's resolved app list (your apps + discover) in Redis.
func (r *Registry) SaveUserCatalog(ctx context.Context, did string, data []byte) error {
	return r.rdb.Set(ctx, userCatalogKey(did), string(data), 24*time.Hour).Err()
}

// GetUserCatalog returns the cached user catalog, or nil if not cached.
func (r *Registry) GetUserCatalog(ctx context.Context, did string) ([]byte, error) {
	val, err := r.rdb.Get(ctx, userCatalogKey(did)).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []byte(val), nil
}

// InvalidateUserCatalog deletes the cached catalog so it gets rebuilt next load.
func (r *Registry) InvalidateUserCatalog(ctx context.Context, did string) error {
	return r.rdb.Del(ctx, userCatalogKey(did)).Err()
}

// AddPinnedApp adds an app to the user's "apps I'm on" list.
func (r *Registry) AddPinnedApp(ctx context.Context, did, collectionPrefix string) error {
	return r.rdb.SAdd(ctx, pinnedAppsKey(did), collectionPrefix).Err()
}

// RemovePinnedApp removes an app from the user's "apps I'm on" list.
func (r *Registry) RemovePinnedApp(ctx context.Context, did, collectionPrefix string) error {
	return r.rdb.SRem(ctx, pinnedAppsKey(did), collectionPrefix).Err()
}

// GetPinnedApps returns the user's manually pinned apps.
func (r *Registry) GetPinnedApps(ctx context.Context, did string) (map[string]bool, error) {
	members, err := r.rdb.SMembers(ctx, pinnedAppsKey(did)).Result()
	if err != nil {
		return nil, err
	}
	result := make(map[string]bool, len(members))
	for _, m := range members {
		result[m] = true
	}
	return result, nil
}

// SetPreferredApps stores which app the user prefers for shared lexicons.
// Keys are collection prefixes, values are app URLs.
func (r *Registry) SetPreferredApps(ctx context.Context, did string, prefs map[string]string) error {
	data, _ := json.Marshal(prefs)
	return r.rdb.Set(ctx, preferredAppsKey(did), string(data), userPrefsTTL).Err()
}

// GetPreferredApps returns the user's preferred app per collection prefix.
func (r *Registry) GetPreferredApps(ctx context.Context, did string) (map[string]string, error) {
	val, err := r.rdb.Get(ctx, preferredAppsKey(did)).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var prefs map[string]string
	json.Unmarshal([]byte(val), &prefs)
	return prefs, nil
}

// GetPreferredAppURL returns the preferred app URL for a collection, or empty string.
func (r *Registry) GetPreferredAppURL(ctx context.Context, did, collection string) string {
	prefs, err := r.GetPreferredApps(ctx, did)
	if err != nil || prefs == nil {
		return ""
	}
	catalog := CatalogByCollection()
	app := MatchApp(collection, catalog)
	if app == nil {
		return ""
	}
	url, ok := prefs[app.CollectionPrefix]
	if !ok {
		return ""
	}
	// Only a client still in the catalog: one taken out of it would keep
	// opening links in an app the settings can no longer show or change.
	for _, a := range CatalogAll() {
		if a.AppURL == url {
			return url
		}
	}
	return ""
}

// mergeAppPrefsScript sets the given apps' switches in the stored map,
// keeping the others, in one step (so two saves can't lose each other's).
var mergeAppPrefsScript = redis.NewScript(`
local cur = {}
local raw = redis.call('GET', KEYS[1])
if raw then cur = cjson.decode(raw) end
-- An old save could store null (a nil map): start afresh.
if type(cur) ~= 'table' then cur = {} end
for k, v in pairs(cjson.decode(ARGV[1])) do cur[k] = v end
local out = cjson.encode(cur)
redis.call('SET', KEYS[1], out, 'EX', ARGV[2])
return out
`)

// SetAppPreferences stores which apps a user wants notifications from.
// Keys are collection prefixes, values are booleans. It merges: apps not
// named keep their setting, so an app that sends a partial or empty map
// (say, after failing to load the saved one) can't wipe the rest.
func (r *Registry) SetAppPreferences(ctx context.Context, did string, changes map[string]bool) error {
	if len(changes) == 0 {
		return nil
	}
	data, _ := json.Marshal(changes)
	out, err := mergeAppPrefsScript.Run(ctx, r.rdb, []string{appPrefsKey(did)},
		string(data), int(userPrefsTTL/time.Second)).Text()
	if err != nil {
		return err
	}
	var prefs map[string]bool
	if err := json.Unmarshal([]byte(out), &prefs); err != nil {
		return err
	}
	// Who switched on each app that's off until they do.
	for _, app := range CatalogAll() {
		if !app.DefaultOff {
			continue
		}
		if _, named := changes[app.CollectionPrefix]; !named {
			continue
		}
		var err error
		if prefs[app.CollectionPrefix] {
			err = r.rdb.SAdd(ctx, appOnKey(app.CollectionPrefix), did).Err()
		} else {
			err = r.rdb.SRem(ctx, appOnKey(app.CollectionPrefix), did).Err()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// SwitchedOn lists who switched on an app that's off by default (its
// people may have left since: check them against who's here).
func (r *Registry) SwitchedOn(ctx context.Context, collectionPrefix string) ([]string, error) {
	return r.rdb.SMembers(ctx, appOnKey(collectionPrefix)).Result()
}

func appOnKey(prefix string) string { return "app_on:" + prefix }

// GetAppPreferences returns the user's per-app notification preferences.
func (r *Registry) GetAppPreferences(ctx context.Context, did string) (map[string]bool, error) {
	key := appPrefsKey(did)
	val, err := r.rdb.Get(ctx, key).Result()
	if err == redis.Nil {
		return nil, nil // no preferences set — allow all
	}
	if err != nil {
		return nil, err
	}
	var prefs map[string]bool
	if err := json.Unmarshal([]byte(val), &prefs); err != nil {
		return nil, err
	}
	return prefs, nil
}

// IsAppEnabled checks if a user wants notifications from a given collection.
// Without a setting, an app is on, unless the catalog has it off until
// switched on (defaultOff).
func (r *Registry) IsAppEnabled(ctx context.Context, did, collection string) bool {
	prefs, err := r.GetAppPreferences(ctx, did)
	if err != nil {
		return true // can't tell: as most apps are
	}
	return enabledIn(prefs, collection)
}

// enabledIn says whether the saved settings let collection's notifications
// through.
func enabledIn(prefs map[string]bool, collection string) bool {
	return enabledWith(prefs, collection, CatalogByCollection())
}

// enabledWith is enabledIn with the catalog's lookup given, for callers
// asking about many collections at once.
func enabledWith(prefs map[string]bool, collection string, catalog map[string]CatalogApp) bool {
	// The longest saved prefix the collection falls under. One longer
	// than the catalog app's wins: a setting saved for an app since taken
	// out of the catalog, or a sub-app now listed under its parent. One
	// shorter counts when it's a catalog app's own (switching Weaver,
	// sh.weaver, off silences sh.weaver.alpha too), not when it's the
	// switch of an app outside the catalog: switching off com.example
	// mustn't silence a catalog app under it (com.example.app).
	saved := ""
	for prefix := range prefs {
		if under(collection, prefix) && len(prefix) > len(saved) {
			saved = prefix
		}
	}
	app := MatchApp(collection, catalog)
	if app != nil {
		if len(saved) > len(app.CollectionPrefix) {
			return prefs[saved]
		}
		if enabled, ok := prefs[app.CollectionPrefix]; ok {
			return enabled
		}
		// The closest shorter saved prefix that's a catalog app's.
		parent := ""
		for prefix := range prefs {
			if _, listed := catalog[prefix]; listed && len(prefix) > len(parent) &&
				len(prefix) < len(app.CollectionPrefix) && under(collection, prefix) {
				parent = prefix
			}
		}
		if parent != "" {
			return prefs[parent]
		}
		return !app.DefaultOff
	}
	if saved != "" {
		return prefs[saved]
	}
	// Outside the catalog, never set: the switch for them all.
	if on, ok := prefs[OtherAppsPref]; ok {
		return on
	}
	return true
}

// under reports whether collection is prefix or one of its NSIDs.
func under(collection, prefix string) bool {
	return collection == prefix || strings.HasPrefix(collection, prefix+".")
}

func New(rdb *redis.Client) *Registry {
	return &Registry{rdb: rdb}
}

func userKey(did string) string  { return "user:" + did }
func notifKey(did string) string { return "notifications:" + did }

func (r *Registry) Register(ctx context.Context, u *User) error {
	prefs, _ := json.Marshal(u.Preferences)
	pipe := r.rdb.Pipeline()
	fields := map[string]interface{}{
		"did":    u.DID,
		"handle": u.Handle,
	}
	// Signing in on another device mustn't reset the push settings chosen
	// on this one: the apps send none at sign-in.
	if u.KeepPreferences {
		pipe.HSetNX(ctx, userKey(u.DID), "preferences", string(prefs))
	} else {
		fields["preferences"] = string(prefs)
	}
	pipe.HSet(ctx, userKey(u.DID), fields)
	pipe.SAdd(ctx, "watched_dids", u.DID)
	_, err := pipe.Exec(ctx)
	return err
}

func indexToken(ctx context.Context, pipe redis.Pipeliner, token, did string) {
	pipe.SAdd(ctx, tokenKey(token), did)
	pipe.Expire(ctx, tokenKey(token), tokenTTL)
}

// AccountsOnDevice returns how many accounts receive pushes on a device.
func (r *Registry) AccountsOnDevice(ctx context.Context, token string) int {
	if token == "" {
		return 0
	}
	n, err := r.rdb.SCard(ctx, tokenKey(token)).Result()
	if err != nil {
		return 1
	}
	return int(n)
}

// Unregister deletes everything stored for did: its registration, device
// token index, notification history and app preferences. The privacy policy
// promises that signing out removes the user's data.
func (r *Registry) Unregister(ctx context.Context, did string) error {
	keys := []string{
		userKey(did), devicesKey(did), notifKey(did), appPrefsKey(did), preferredAppsKey(did),
		pinnedAppsKey(did), userCatalogKey(did), SessionsKey(did), otherAppsKey(did),
		bskyPrefsKey(did), liveLevelKey(did), livePeopleKey(did),
	}
	keys = append(keys, blocks.Keys(did)...)
	if err := unregisterScript.Run(ctx, r.rdb, keys, did).Err(); err != nil {
		return err
	}
	// Out of the lists of who switched on an off-by-default app.
	for _, app := range CatalogAll() {
		if app.DefaultOff {
			if err := r.rdb.SRem(ctx, appOnKey(app.CollectionPrefix), did).Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// KEYS: user, devices, then every other key to delete. ARGV: did.
// Each device stays indexed for the other accounts signed in on it.
var unregisterScript = redis.NewScript(`
local function unindex(token)
	if token and token ~= '' then
		redis.call('SREM', 'token_dids:' .. token, ARGV[1])
		local tk = 'token:' .. token
		if redis.call('GET', tk) == ARGV[1] then
			redis.call('DEL', tk)
		end
	end
end
unindex(redis.call('HGET', KEYS[1], 'deviceToken'))
for _, v in ipairs(redis.call('HVALS', KEYS[2])) do
	unindex(cjson.decode(v).token)
end
redis.call('DEL', unpack(KEYS))
redis.call('SREM', 'watched_dids', ARGV[1])
return 0
`)

// SetHandle updates the handle of an account that exists.
func (r *Registry) SetHandle(ctx context.Context, did, handle string) error {
	if n, err := r.rdb.Exists(ctx, userKey(did)).Result(); err != nil || n == 0 {
		return err
	}
	return r.rdb.HSet(ctx, userKey(did), "handle", handle).Err()
}

func (r *Registry) GetUser(ctx context.Context, did string) (*User, error) {
	vals, err := r.rdb.HGetAll(ctx, userKey(did)).Result()
	if err != nil {
		return nil, err
	}
	if len(vals) == 0 {
		return nil, fmt.Errorf("user not found: %s", did)
	}

	u := &User{
		DID:    vals["did"],
		Handle: vals["handle"],
	}
	if p, ok := vals["preferences"]; ok {
		json.Unmarshal([]byte(p), &u.Preferences)
	}
	return u, nil
}

func (r *Registry) UpdatePreferences(ctx context.Context, did string, prefs Preferences) error {
	p, _ := json.Marshal(prefs)
	return r.rdb.HSet(ctx, userKey(did), "preferences", string(p)).Err()
}

func (r *Registry) GetWatchedDIDs(ctx context.Context) ([]string, error) {
	return r.rdb.SMembers(ctx, "watched_dids").Result()
}

func (r *Registry) IsWatched(ctx context.Context, did string) (bool, error) {
	return r.rdb.SIsMember(ctx, "watched_dids", did).Result()
}

// RemoveByToken stops pushes to a device token for every account on it
// (the token is dead, or the phone signed out). Does NOT unregister: the
// accounts stay watched so they can re-register their token next time the
// app opens.
func (r *Registry) RemoveByToken(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	dids, err := r.rdb.SMembers(ctx, tokenKey(token)).Result()
	if err != nil {
		return err
	}
	if legacy, err := r.rdb.Get(ctx, legacyTokenKey(token)).Result(); err == nil {
		dids = append(dids, legacy)
	}
	for _, did := range dids {
		if err := r.removeToken(ctx, token, did, true); err != nil {
			return err
		}
	}
	return r.rdb.Del(ctx, tokenKey(token), legacyTokenKey(token)).Err()
}

// RemoveTokenFor stops pushes to a device token for one account (that
// account signed out on the phone, or the token is dead). The account's
// devices holding it stay listed, unable to get pushes, so a device keeps
// its name and its session until it signs out or gets a new token.
func (r *Registry) RemoveTokenFor(ctx context.Context, token, did string) error {
	return r.removeToken(ctx, token, did, false)
}

// removeToken clears token from did's devices. rejected: a push service
// said it's dead (the sweep counts its week from then); otherwise it's a
// release, which says nothing about the app.
func (r *Registry) removeToken(ctx context.Context, token, did string, rejected bool) error {
	if token == "" || did == "" {
		return nil
	}
	log.Printf("cleared token for %s (%s…)", did, tokenPrefix(token))
	// The token is checked and removed in one script, so a fresh
	// registration with a new token can't be lost between the two.
	return removeTokenScript.Run(ctx, r.rdb, []string{userKey(did), devicesKey(did), tokenKey(token), legacyTokenKey(token)}, token, did, deadStamp(rejected)).Err()
}

func deadStamp(rejected bool) int64 {
	if rejected {
		return time.Now().Unix()
	}
	return 0
}

// KEYS: user, devices, token index, legacy token index. ARGV: token, did,
// rejected-at (0: a release, not a rejection).
var removeTokenScript = redis.NewScript(`
if redis.call('HGET', KEYS[1], 'deviceToken') == ARGV[1] then
	redis.call('HDEL', KEYS[1], 'deviceToken', 'platform', 'pushP256dh', 'pushAuth')
end
local all = redis.call('HGETALL', KEYS[2])
for i = 1, #all, 2 do
	local d = cjson.decode(all[i+1])
	if d.token == ARGV[1] then
		d.token = ''
		d.p256dh = nil
		d.auth = nil
		if tonumber(ARGV[3]) > 0 then d.deadSince = tonumber(ARGV[3]) end
		redis.call('HSET', KEYS[2], all[i], cjson.encode(d))
	end
end
redis.call('SREM', KEYS[3], ARGV[2])
if redis.call('GET', KEYS[4]) == ARGV[2] then
	redis.call('DEL', KEYS[4])
end
return 0
`)

// StoreNotification appends a notification to the user's history, capped at 50.
func (r *Registry) StoreNotification(ctx context.Context, did string, notif interface{}) error {
	data, err := json.Marshal(notif)
	if err != nil {
		return err
	}
	key := notifKey(did)
	pipe := r.rdb.Pipeline()
	pipe.LPush(ctx, key, string(data))
	pipe.LTrim(ctx, key, 0, 49)
	pipe.Expire(ctx, key, 30*24*time.Hour)
	_, err = pipe.Exec(ctx)
	return err
}

// insertByTimeScript inserts ARGV[2] before the first notification older
// than ARGV[1] (createdAt, RFC 3339 in UTC, which sorts as text), or at the
// end, then trims to the newest 50.
var insertByTimeScript = redis.NewScript(`
local vals = redis.call('LRANGE', KEYS[1], 0, -1)
local placed = false
for _, v in ipairs(vals) do
  local ok, n = pcall(cjson.decode, v)
  if ok and type(n) == 'table' and type(n.createdAt) == 'string' and n.createdAt < ARGV[1] then
    redis.call('LINSERT', KEYS[1], 'BEFORE', v, ARGV[2])
    placed = true
    break
  end
end
if not placed then redis.call('RPUSH', KEYS[1], ARGV[2]) end
redis.call('LTRIM', KEYS[1], 0, 49)
redis.call('PEXPIRE', KEYS[1], ARGV[3])
return 1
`)

// InsertNotificationByTime stores notif in time order (the list is newest
// first) rather than on top: for one that happened a while ago (found by
// catch-up). One older than the 50 kept is dropped.
func (r *Registry) InsertNotificationByTime(ctx context.Context, did, createdAt string, notif interface{}) error {
	data, err := json.Marshal(notif)
	if err != nil {
		return err
	}
	return insertByTimeScript.Run(ctx, r.rdb, []string{notifKey(did)}, createdAt, string(data), (30 * 24 * time.Hour).Milliseconds()).Err()
}

// GetNotifications returns recent notifications for a user.
func (r *Registry) GetNotifications(ctx context.Context, did string) ([]json.RawMessage, error) {
	vals, err := r.rdb.LRange(ctx, notifKey(did), 0, 49).Result()
	if err != nil {
		return nil, err
	}
	result := make([]json.RawMessage, len(vals))
	for i, v := range vals {
		result[i] = json.RawMessage(v)
	}
	return result, nil
}

// incompleteKey holds the users with notifications missing details (a
// service was down when they arrived), for the sweep to fill in: a sorted
// set scored by when each was last marked, in ms.
const incompleteKey = "notifs_incomplete"

// MarkIncomplete notes that did has a notification missing details.
func (r *Registry) MarkIncomplete(ctx context.Context, did string) error {
	return r.rdb.ZAdd(ctx, incompleteKey, redis.Z{Score: float64(time.Now().UnixMilli()), Member: did}).Err()
}

// IncompleteUsers lists users with notifications missing details.
func (r *Registry) IncompleteUsers(ctx context.Context) ([]string, error) {
	return r.rdb.ZRange(ctx, incompleteKey, 0, -1).Result()
}

// unmarkScript removes a user unless they were marked at or after ARGV[2].
var unmarkScript = redis.NewScript(`
local score = redis.call('ZSCORE', KEYS[1], ARGV[1])
if score and tonumber(score) < tonumber(ARGV[2]) then
  return redis.call('ZREM', KEYS[1], ARGV[1])
end
return 0
`)

// UnmarkIncomplete drops did from the users to fill in, unless they were
// marked again after since (a notification stored while the sweep read
// their inbox keeps its mark).
func (r *Registry) UnmarkIncomplete(ctx context.Context, did string, since time.Time) error {
	return unmarkScript.Run(ctx, r.rdb, []string{incompleteKey}, did, since.UnixMilli()).Err()
}

// FindNotification returns did's stored notification with this URI, or nil.
func (r *Registry) FindNotification(ctx context.Context, did, uri string) (json.RawMessage, error) {
	vals, err := r.GetNotifications(ctx, did)
	if err != nil {
		return nil, err
	}
	for _, v := range vals {
		var n struct {
			URI string `json:"uri"`
		}
		if json.Unmarshal(v, &n) == nil && n.URI == uri {
			return v, nil
		}
	}
	return nil, nil
}

// replaceScript swaps the stored notification whose uri is ARGV[1] for
// ARGV[2], wherever it now sits (new ones may have been pushed in front).
var replaceScript = redis.NewScript(`
local vals = redis.call('LRANGE', KEYS[1], 0, -1)
for i, v in ipairs(vals) do
  local ok, n = pcall(cjson.decode, v)
  if ok and type(n) == 'table' and n.uri == ARGV[1] then
    redis.call('LSET', KEYS[1], i - 1, ARGV[2])
    return 1
  end
end
return 0
`)

// ReplaceNotification stores notif in place of did's notification with
// this URI. It reports whether that notification was still there.
func (r *Registry) ReplaceNotification(ctx context.Context, did, uri string, notif interface{}) (bool, error) {
	data, err := json.Marshal(notif)
	if err != nil {
		return false, err
	}
	n, err := replaceScript.Run(ctx, r.rdb, []string{notifKey(did)}, uri, string(data)).Int()
	return n == 1, err
}

// ClearNotifications removes all stored notifications for a user.
func (r *Registry) ClearNotifications(ctx context.Context, did string) error {
	return r.rdb.Del(ctx, notifKey(did)).Err()
}

// deleteScript removes the notification whose uri is ARGV[1], found and
// removed in one step, so a fill-in rewriting it meanwhile can't undo the
// delete.
var deleteScript = redis.NewScript(`
local vals = redis.call('LRANGE', KEYS[1], 0, -1)
for i, v in ipairs(vals) do
  local ok, n = pcall(cjson.decode, v)
  if ok and type(n) == 'table' and n.uri == ARGV[1] then
    redis.call('LSET', KEYS[1], i - 1, '__deleted__')
    redis.call('LREM', KEYS[1], 1, '__deleted__')
    return 1
  end
end
return 0
`)

// DeleteNotification removes a specific notification by its URI from the user's list.
func (r *Registry) DeleteNotification(ctx context.Context, did string, uri string) error {
	return deleteScript.Run(ctx, r.rdb, []string{notifKey(did)}, uri).Err()
}

// SaveCursor persists the Jetstream cursor.
func (r *Registry) SaveCursor(ctx context.Context, cursor int64) error {
	return r.rdb.Set(ctx, "cursor", cursor, 0).Err()
}

// GetCursor retrieves the last saved Jetstream cursor.
func (r *Registry) GetCursor(ctx context.Context) (int64, error) {
	val, err := r.rdb.Get(ctx, "cursor").Int64()
	if err == redis.Nil {
		return 0, nil
	}
	return val, err
}

func tokenPrefix(token string) string { return push.TokenPrefix(token) }
