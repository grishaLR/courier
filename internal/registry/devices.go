package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// MaxDevices is how many devices one account pushes to. Signing in on one
// more drops the device that has been silent longest.
const MaxDevices = 10

// Device is one place an account's pushes go: an app install on a phone,
// tablet or computer. Notification settings are the account's for now; a
// device-level override can be added here later.
type Device struct {
	// ID is the install's own ID (the apps make one and keep it). Older
	// apps send none: their token stands in (see TokenDeviceID).
	ID string `json:"id"`
	// Token is the APNs/FCM token, or the UnifiedPush endpoint. Empty: the
	// device is signed in but can't receive pushes right now.
	Token    string `json:"token"`
	Platform string `json:"platform"` // "ios", "android" (FCM) or "unifiedpush"
	// Web Push keys, only for "unifiedpush".
	P256dh string `json:"p256dh,omitempty"`
	Auth   string `json:"auth,omitempty"`
	// Name is what the app calls the device ("iPhone", "Pixel 8").
	Name string `json:"name,omitempty"`
	// Session is SessionHash of the session that last registered the
	// device: signing that session out removes the device, even from an
	// older app that sends no ID.
	Session  string `json:"session,omitempty"`
	AddedAt  int64  `json:"addedAt"`  // unix seconds
	LastSeen int64  `json:"lastSeen"` // unix seconds: last registration or token update

	// What the stale-account sweep goes by (unix seconds; 0: never/unknown).
	// PushedAt: the last push a push service accepted for the token.
	PushedAt int64 `json:"pushedAt,omitempty"`
	// DeadSince: when a push service rejected the token, which was cleared.
	DeadSince int64 `json:"deadSince,omitempty"`
	// NotifOffSince: since when the app has reported notifications off.
	NotifOffSince int64 `json:"notifOffSince,omitempty"`
	// Checks: the app ignores check pushes quietly, so it can get real
	// ones (older Android apps would show one; theirs is a dry run).
	Checks bool `json:"checks,omitempty"`
	// ActiveAt: the last time someone used one of the device's
	// notifications: expanded it to see more, or tapped one of its actions
	// (unix seconds; 0: never).
	ActiveAt int64 `json:"activeAt,omitempty"`

	// NotificationsOn is what the app reported with this registration;
	// nil: it didn't say. PutDevice turns it into NotifOffSince.
	NotificationsOn *bool `json:"-"`
}

// CanPush says whether a push can be sent to the device.
func (d *Device) CanPush() bool { return d.Token != "" }

func devicesKey(did string) string { return "devices:" + did }

// SessionHash is how devices refer to a session without storing it.
func SessionHash(sessionToken string) string {
	if sessionToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("session:" + sessionToken))
	return hex.EncodeToString(sum[:16])
}

// TokenDeviceID names a device from its push token, for apps that send no
// install ID.
func TokenDeviceID(token string) string {
	sum := sha256.Sum256([]byte("token:" + token))
	return "t-" + hex.EncodeToString(sum[:8])
}

// Devices returns the account's devices, most recently seen first. An
// account registered before devices existed gets its one push target
// moved into the list first.
func (r *Registry) Devices(ctx context.Context, did string) ([]Device, error) {
	if err := r.migrateLegacyTarget(ctx, did); err != nil {
		return nil, err
	}
	vals, err := r.rdb.HGetAll(ctx, devicesKey(did)).Result()
	if err != nil {
		return nil, err
	}
	out := make([]Device, 0, len(vals))
	for _, v := range vals {
		var d Device
		if json.Unmarshal([]byte(v), &d) == nil && d.ID != "" {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastSeen != out[j].LastSeen {
			return out[i].LastSeen > out[j].LastSeen
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Device returns one of the account's devices, or nil.
func (r *Registry) Device(ctx context.Context, did, id string) (*Device, error) {
	devs, err := r.Devices(ctx, did)
	if err != nil {
		return nil, err
	}
	for i := range devs {
		if devs[i].ID == id {
			return &devs[i], nil
		}
	}
	return nil, nil
}

// DeviceBySession returns the device the session last registered, or nil.
// It only reads.
func (r *Registry) DeviceBySession(ctx context.Context, did, sessionHash string) (*Device, error) {
	if sessionHash == "" {
		return nil, nil
	}
	devs, err := r.Devices(ctx, did)
	if err != nil {
		return nil, err
	}
	for i := range devs {
		if devs[i].Session == sessionHash {
			return &devs[i], nil
		}
	}
	return nil, nil
}

// ClaimLegacyDevice links the session to the account's device from before
// devices existed, when exactly one is still unclaimed, and returns it.
// Before then an account had one push target, so a session from that time
// is that device. The caller checks the session is that old: a newer one
// is another device and would take the phone's pushes.
func (r *Registry) ClaimLegacyDevice(ctx context.Context, did, sessionHash string) (*Device, error) {
	if sessionHash == "" {
		return nil, nil
	}
	devs, err := r.Devices(ctx, did)
	if err != nil {
		return nil, err
	}
	var unclaimed []int
	for i := range devs {
		if devs[i].Session == sessionHash {
			return &devs[i], nil
		}
		if devs[i].Session == "" && strings.HasPrefix(devs[i].ID, "t-") {
			unclaimed = append(unclaimed, i)
		}
	}
	if len(unclaimed) != 1 {
		return nil, nil
	}
	d := devs[unclaimed[0]]
	d.Session = sessionHash
	data, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	// Claimed only if still unclaimed: two sessions can't both take it.
	ok, err := claimScript.Run(ctx, r.rdb, []string{devicesKey(did)}, d.ID, string(data)).Bool()
	if err != nil || !ok {
		return nil, err
	}
	return &d, nil
}

// DevicesSince returns when devices went live, recording now the first
// time. Sessions made before it may claim a device from before devices.
func (r *Registry) DevicesSince(ctx context.Context) (time.Time, error) {
	now := time.Now().Unix()
	if err := r.rdb.SetNX(ctx, "devices:since", now, 0).Err(); err != nil {
		return time.Time{}, err
	}
	secs, err := r.rdb.Get(ctx, "devices:since").Int64()
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(secs, 0), nil
}

// KEYS: devices. ARGV: id, claimed device JSON.
var claimScript = redis.NewScript(`
local v = redis.call('HGET', KEYS[1], ARGV[1])
if not v then return 0 end
local s = cjson.decode(v).session
if s and s ~= '' then return 0 end
redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
return 1
`)

// PutDevice adds the device or updates it, keeping its name and when it
// was added when the update has none. Another of the account's devices
// holding the same token is the same install from before it sent an ID
// (or a reinstall), so it's replaced. Past MaxDevices, the device silent
// longest is dropped.
func (r *Registry) PutDevice(ctx context.Context, did string, d Device) error {
	if err := r.migrateLegacyTarget(ctx, did); err != nil {
		return err
	}
	// What the stored device already knows (its name, when it was added,
	// its sweep fields) is merged in the script, from the record as it is
	// then: a report or a push recorded meanwhile isn't lost. A new
	// registration means the app is there: no rejected token stands.
	now := time.Now().Unix()
	d.AddedAt, d.LastSeen = now, now
	d.PushedAt, d.DeadSince, d.NotifOffSince, d.ActiveAt = 0, 0, 0, 0
	report := ""
	if d.NotificationsOn != nil {
		report = "0"
		if *d.NotificationsOn {
			report = "1"
		}
	}
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	removed, err := putDeviceScript.Run(ctx, r.rdb, []string{devicesKey(did)}, d.ID, string(data), d.Token, MaxDevices, report, now).StringSlice()
	if err != nil && err != redis.Nil {
		return err
	}
	pipe := r.rdb.Pipeline()
	if d.Token != "" {
		indexToken(ctx, pipe, d.Token, did)
	}
	for _, tok := range removed {
		if tok != "" && tok != d.Token {
			pipe.SRem(ctx, tokenKey(tok), did)
		}
	}
	_, err = pipe.Exec(ctx)
	return err
}

// KEYS: devices. ARGV: id, device JSON, token, max, notifications report
// ("1" on, "0" off, "" not said), now.
// Returns the tokens of devices it removed.
var putDeviceScript = redis.NewScript(`
local all = redis.call('HGETALL', KEYS[1])
local removed = {}
local count = 0
local exists = false
local old = nil
local oldestId, oldestSeen = nil, nil
for i = 1, #all, 2 do
	local id, d = all[i], cjson.decode(all[i+1])
	if id == ARGV[1] then
		exists = true
		old = d
		if d.token and d.token ~= ARGV[3] then table.insert(removed, d.token) end
	elseif ARGV[3] ~= '' and d.token == ARGV[3] then
		redis.call('HDEL', KEYS[1], id)
	else
		count = count + 1
		local seen = tonumber(d.lastSeen) or 0
		if oldestSeen == nil or seen < oldestSeen then oldestId, oldestSeen = id, seen end
	end
end
if not exists and count >= tonumber(ARGV[4]) and oldestId then
	local d = cjson.decode(redis.call('HGET', KEYS[1], oldestId))
	if d.token then table.insert(removed, d.token) end
	redis.call('HDEL', KEYS[1], oldestId)
end
local new = cjson.decode(ARGV[2])
if old then
	new.addedAt = old.addedAt or new.addedAt
	if new.name == nil or new.name == '' then new.name = old.name end
	if old.token == new.token then new.pushedAt = old.pushedAt end
	new.notifOffSince = old.notifOffSince
	new.activeAt = old.activeAt
end
if ARGV[5] == '1' then
	new.notifOffSince = nil
elseif ARGV[5] == '0' and (tonumber(new.notifOffSince) or 0) == 0 then
	new.notifOffSince = tonumber(ARGV[6])
end
redis.call('HSET', KEYS[1], ARGV[1], cjson.encode(new))
return removed
`)

func (r *Registry) rawDevice(ctx context.Context, did, id string) (*Device, error) {
	v, err := r.rdb.HGet(ctx, devicesKey(did), id).Result()
	if err != nil {
		return nil, err
	}
	var d Device
	if err := json.Unmarshal([]byte(v), &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// RemoveDevice takes a device off the account. Returns it, or nil when it
// wasn't there.
func (r *Registry) RemoveDevice(ctx context.Context, did, id string) (*Device, error) {
	d, err := r.rawDevice(ctx, did, id)
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	n, err := r.rdb.HDel(ctx, devicesKey(did), id).Result()
	if err != nil || n == 0 {
		return nil, err
	}
	r.unindexIfUnused(ctx, did, d.Token)
	return d, nil
}

// RemoveSessionDevices takes off every device the session registered.
func (r *Registry) RemoveSessionDevices(ctx context.Context, did, sessionHash string) error {
	if sessionHash == "" {
		return nil
	}
	devs, err := r.Devices(ctx, did)
	if err != nil {
		return err
	}
	for _, d := range devs {
		if d.Session == sessionHash {
			if _, err := r.RemoveDevice(ctx, did, d.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// unindexIfUnused drops the account from a token's index once none of its
// devices holds the token.
func (r *Registry) unindexIfUnused(ctx context.Context, did, token string) {
	if token == "" {
		return
	}
	devs, err := r.Devices(ctx, did)
	if err != nil {
		return
	}
	for _, d := range devs {
		if d.Token == token {
			return
		}
	}
	r.rdb.SRem(ctx, tokenKey(token), did)
}

// migrateLegacyTarget moves the push target stored on the account (before
// devices existed) into its device list. Runs once per account: the old
// fields are cleared as the device is written.
func (r *Registry) migrateLegacyTarget(ctx context.Context, did string) error {
	vals, err := r.rdb.HMGet(ctx, userKey(did), "deviceToken", "platform", "pushP256dh", "pushAuth").Result()
	if err != nil {
		return err
	}
	token, _ := vals[0].(string)
	if token == "" {
		return nil
	}
	platform, _ := vals[1].(string)
	p256dh, _ := vals[2].(string)
	auth, _ := vals[3].(string)
	now := time.Now().Unix()
	d := Device{ID: TokenDeviceID(token), Token: token, Platform: platform, P256dh: p256dh, Auth: auth, AddedAt: now, LastSeen: now}
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return migrateScript.Run(ctx, r.rdb, []string{userKey(did), devicesKey(did)}, token, d.ID, string(data)).Err()
}

// KEYS: user, devices. ARGV: token, id, device JSON.
var migrateScript = redis.NewScript(`
if redis.call('HGET', KEYS[1], 'deviceToken') ~= ARGV[1] then return 0 end
redis.call('HSETNX', KEYS[2], ARGV[2], ARGV[3])
redis.call('HDEL', KEYS[1], 'deviceToken', 'platform', 'pushP256dh', 'pushAuth')
return 1
`)

// SessionsKey is the set of an account's session tokens (see the oauth
// session store), so signing out can tell whether it was the last one.
func SessionsKey(did string) string { return "did_sessions:" + did }

// MarkPushed records that a push service accepted a push to token, on each
// account's device holding it. At most once an hour per device, so busy
// accounts don't rewrite their devices on every push.
func (r *Registry) MarkPushed(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	dids, err := r.rdb.SMembers(ctx, tokenKey(token)).Result()
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	for _, did := range dids {
		if err := markPushedScript.Run(ctx, r.rdb, []string{devicesKey(did)}, token, now, now-3600).Err(); err != nil && err != redis.Nil {
			return err
		}
	}
	return nil
}

// KEYS: devices. ARGV: token, now, stale-before.
var markPushedScript = redis.NewScript(`
local all = redis.call('HGETALL', KEYS[1])
for i = 1, #all, 2 do
	local d = cjson.decode(all[i+1])
	if d.token == ARGV[1] and (tonumber(d.pushedAt) or 0) < tonumber(ARGV[3]) then
		d.pushedAt = tonumber(ARGV[2])
		redis.call('HSET', KEYS[1], all[i], cjson.encode(d))
	end
end
return 0
`)

// MarkActive records that someone used one of the device's notifications
// (at most once a minute). False if there's no such device.
func (r *Registry) MarkActive(ctx context.Context, did, id string) (bool, error) {
	if did == "" || id == "" {
		return false, nil
	}
	now := time.Now().Unix()
	return markActiveScript.Run(ctx, r.rdb, []string{devicesKey(did)}, id, now, now-60).Bool()
}

// KEYS: devices. ARGV: id, now, stale-before.
var markActiveScript = redis.NewScript(`
local v = redis.call('HGET', KEYS[1], ARGV[1])
if not v then return 0 end
local d = cjson.decode(v)
if (tonumber(d.activeAt) or 0) < tonumber(ARGV[3]) then
	d.activeAt = tonumber(ARGV[2])
	redis.call('HSET', KEYS[1], ARGV[1], cjson.encode(d))
end
return 1
`)

// SetNotifications records whether the device lets Courier show
// notifications, without touching its token: the notifications-off clock
// starts at the first "off" and stops at "on". False if there's no such
// device.
func (r *Registry) SetNotifications(ctx context.Context, did, id string, on bool) (bool, error) {
	flag := 0
	if on {
		flag = 1
	}
	return setNotifsScript.Run(ctx, r.rdb, []string{devicesKey(did)}, id, flag, time.Now().Unix()).Bool()
}

// KEYS: devices. ARGV: id, on (1/0), now.
var setNotifsScript = redis.NewScript(`
local v = redis.call('HGET', KEYS[1], ARGV[1])
if not v then return 0 end
local d = cjson.decode(v)
if ARGV[2] == '1' then
	d.notifOffSince = nil
elseif (tonumber(d.notifOffSince) or 0) == 0 then
	d.notifOffSince = tonumber(ARGV[3])
end
redis.call('HSET', KEYS[1], ARGV[1], cjson.encode(d))
return 1
`)
