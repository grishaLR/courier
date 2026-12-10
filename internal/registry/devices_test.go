package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

func put(t *testing.T, r *Registry, did string, d Device) {
	t.Helper()
	if err := r.PutDevice(context.Background(), did, d); err != nil {
		t.Fatal(err)
	}
}

func tokens(t *testing.T, r *Registry, did string) map[string]string {
	t.Helper()
	devs, err := r.Devices(context.Background(), did)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, d := range devs {
		out[d.ID] = d.Token
	}
	return out
}

// Every device keeps its pushes: a simulator signing in no longer takes
// the phone's.
func TestDevicesAreKeptSideBySide(t *testing.T) {
	r := testRegistry(t)
	put(t, r, "did:plc:a", Device{ID: "phone-install", Token: "apns-phone", Platform: "ios", Name: "iPhone"})
	put(t, r, "did:plc:a", Device{ID: "sim-install", Token: "apns-sim", Platform: "ios"})
	put(t, r, "did:plc:a", Device{ID: "emu-install", Platform: "android"}) // no token yet
	got := tokens(t, r, "did:plc:a")
	if len(got) != 3 || got["phone-install"] != "apns-phone" || got["sim-install"] != "apns-sim" || got["emu-install"] != "" {
		t.Fatalf("devices: %v", got)
	}
	// A new token for one device replaces only its own.
	put(t, r, "did:plc:a", Device{ID: "phone-install", Token: "apns-phone-2", Platform: "ios"})
	got = tokens(t, r, "did:plc:a")
	if got["phone-install"] != "apns-phone-2" || got["sim-install"] != "apns-sim" {
		t.Fatalf("after rotation: %v", got)
	}
	// Its name and when it was added are kept.
	d, _ := r.Device(context.Background(), "did:plc:a", "phone-install")
	if d.Name != "iPhone" || d.AddedAt == 0 {
		t.Fatalf("kept fields: %+v", d)
	}
	// The old token no longer points at the account; the new one does.
	ctx := context.Background()
	if ok, _ := r.rdb.SIsMember(ctx, tokenKey("apns-phone"), "did:plc:a").Result(); ok {
		t.Fatal("old token still indexed")
	}
	if ok, _ := r.rdb.SIsMember(ctx, tokenKey("apns-phone-2"), "did:plc:a").Result(); !ok {
		t.Fatal("new token not indexed")
	}
}

// The same install known by its token (an older app) and then by its ID
// (after updating) is one device, not two.
func TestSameTokenIsOneDevice(t *testing.T) {
	r := testRegistry(t)
	put(t, r, "did:plc:a", Device{ID: TokenDeviceID("tok"), Token: "tok", Platform: "ios"})
	put(t, r, "did:plc:a", Device{ID: "install-1", Token: "tok", Platform: "ios"})
	if got := tokens(t, r, "did:plc:a"); len(got) != 1 || got["install-1"] != "tok" {
		t.Fatalf("devices: %v", got)
	}
	if ok, _ := r.rdb.SIsMember(context.Background(), tokenKey("tok"), "did:plc:a").Result(); !ok {
		t.Fatal("token index lost")
	}
}

// Past the cap, the device silent longest is dropped.
func TestDeviceCapDropsTheQuietest(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	for i := 0; i < MaxDevices; i++ {
		put(t, r, "did:plc:a", Device{ID: fmt.Sprintf("dev-%02d", i), Token: fmt.Sprintf("tok-%02d", i), Platform: "ios"})
	}
	// Make dev-03 the quietest.
	d, _ := r.rawDevice(ctx, "did:plc:a", "dev-03")
	d.LastSeen = 1
	raw, _ := jsonString(d)
	r.rdb.HSet(ctx, devicesKey("did:plc:a"), "dev-03", raw)

	put(t, r, "did:plc:a", Device{ID: "new-one", Token: "tok-new", Platform: "ios"})
	got := tokens(t, r, "did:plc:a")
	if len(got) != MaxDevices {
		t.Fatalf("%d devices", len(got))
	}
	if _, ok := got["dev-03"]; ok {
		t.Fatal("the quietest device was kept")
	}
	if got["new-one"] != "tok-new" {
		t.Fatal("new device not added")
	}
	if ok, _ := r.rdb.SIsMember(ctx, tokenKey("tok-03"), "did:plc:a").Result(); ok {
		t.Fatal("dropped device's token still indexed")
	}
	// Updating a device already there never drops another.
	put(t, r, "did:plc:a", Device{ID: "dev-05", Token: "tok-05b", Platform: "ios"})
	if got := tokens(t, r, "did:plc:a"); len(got) != MaxDevices {
		t.Fatalf("update changed the count: %d", len(got))
	}
}

// An account registered before devices existed keeps its push target, as
// its first device.
func TestLegacyTargetBecomesADevice(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	r.rdb.HSet(ctx, userKey("did:plc:old"), "did", "did:plc:old", "deviceToken", "https://up/e", "platform", "unifiedpush", "pushP256dh", "k", "pushAuth", "a")
	devs, err := r.Devices(ctx, "did:plc:old")
	if err != nil || len(devs) != 1 {
		t.Fatalf("devices: %+v %v", devs, err)
	}
	d := devs[0]
	if d.ID != TokenDeviceID("https://up/e") || d.Token != "https://up/e" || d.Platform != "unifiedpush" || d.P256dh != "k" || d.Auth != "a" {
		t.Fatalf("migrated: %+v", d)
	}
	if v, _ := r.rdb.HGet(ctx, userKey("did:plc:old"), "deviceToken").Result(); v != "" {
		t.Fatal("old fields left on the account")
	}
	// Reading again doesn't add another.
	if devs, _ := r.Devices(ctx, "did:plc:old"); len(devs) != 1 {
		t.Fatalf("%d devices", len(devs))
	}
}

// A dead token stops that device's pushes for every account on it; the
// device stays listed (name, session) and the other devices keep theirs.
func TestDeadTokenClearsOnlyThatDevice(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	for _, did := range []string{"did:plc:a", "did:plc:b"} {
		put(t, r, did, Device{ID: "shared-phone", Token: "phone", Platform: "ios"})
	}
	put(t, r, "did:plc:a", Device{ID: "tablet", Token: "tablet-tok", Platform: "ios"})
	if n := r.AccountsOnDevice(ctx, "phone"); n != 2 {
		t.Fatalf("accounts on device = %d", n)
	}
	if err := r.RemoveByToken(ctx, "phone"); err != nil {
		t.Fatal(err)
	}
	if got := tokens(t, r, "did:plc:a"); len(got) != 2 || got["tablet"] != "tablet-tok" || got["shared-phone"] != "" {
		t.Fatalf("a: %v", got)
	}
	if got := tokens(t, r, "did:plc:b"); len(got) != 1 || got["shared-phone"] != "" {
		t.Fatalf("b: %v", got)
	}
	if n, _ := r.rdb.Exists(ctx, tokenKey("phone")).Result(); n != 0 {
		t.Fatal("token index left")
	}
}

// One account signing out on a shared phone leaves the others' pushes.
func TestRemoveTokenForOneAccount(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	for _, did := range []string{"did:plc:a", "did:plc:b"} {
		put(t, r, did, Device{ID: "phone", Token: "phone-tok", Platform: "ios"})
	}
	if err := r.RemoveTokenFor(ctx, "phone-tok", "did:plc:a"); err != nil {
		t.Fatal(err)
	}
	if tokens(t, r, "did:plc:a")["phone"] != "" || tokens(t, r, "did:plc:b")["phone"] != "phone-tok" {
		t.Fatal("wrong account cleared")
	}
	if n := r.AccountsOnDevice(ctx, "phone-tok"); n != 1 {
		t.Fatalf("accounts on device = %d", n)
	}
}

// Signing a session out removes the devices it registered, even from an
// older app that sends no ID.
func TestRemoveSessionDevices(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	put(t, r, "did:plc:a", Device{ID: TokenDeviceID("old-app"), Token: "old-app", Platform: "android", Session: SessionHash("s1")})
	put(t, r, "did:plc:a", Device{ID: "other", Token: "other-tok", Platform: "ios", Session: SessionHash("s2")})
	if d, _ := r.DeviceBySession(ctx, "did:plc:a", SessionHash("s1")); d == nil || d.Token != "old-app" {
		t.Fatalf("by session: %+v", d)
	}
	if err := r.RemoveSessionDevices(ctx, "did:plc:a", SessionHash("s1")); err != nil {
		t.Fatal(err)
	}
	if got := tokens(t, r, "did:plc:a"); len(got) != 1 || got["other"] != "other-tok" {
		t.Fatalf("devices: %v", got)
	}
	if ok, _ := r.rdb.SIsMember(ctx, tokenKey("old-app"), "did:plc:a").Result(); ok {
		t.Fatal("removed device's token still indexed")
	}
}

func TestUnregisterDeletesAllUserData(t *testing.T) {
	ctx := context.Background()
	r := testRegistry(t)
	did := "did:plc:gone"
	if err := r.Register(ctx, &User{DID: did}); err != nil {
		t.Fatal(err)
	}
	put(t, r, did, Device{ID: "d1", Token: "tok-1", Platform: "ios"})
	put(t, r, did, Device{ID: "d2", Token: "tok-shared", Platform: "ios"})
	r.rdb.SAdd(ctx, SessionsKey(did), "s")
	r.rdb.RPush(ctx, notifKey(did), "{}")
	r.rdb.HSet(ctx, appPrefsKey(did), "app.bsky", "1")
	r.rdb.Set(ctx, preferredAppsKey(did), "[]", 0)
	r.rdb.SAdd(ctx, pinnedAppsKey(did), "app.bsky")
	r.rdb.Set(ctx, userCatalogKey(did), "[]", 0)
	// Another account's data must survive, on a device they share too.
	r.Register(ctx, &User{DID: "did:plc:other"})
	put(t, r, "did:plc:other", Device{ID: "d", Token: "tok-shared", Platform: "ios"})

	if err := r.Unregister(ctx, did); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{userKey(did), devicesKey(did), notifKey(did), appPrefsKey(did), preferredAppsKey(did),
		pinnedAppsKey(did), userCatalogKey(did), SessionsKey(did), tokenKey("tok-1")} {
		if n, _ := r.rdb.Exists(ctx, k).Result(); n != 0 {
			t.Errorf("%s survived unregister", k)
		}
	}
	if ok, _ := r.rdb.SIsMember(ctx, "watched_dids", did).Result(); ok {
		t.Error("still watched")
	}
	if got, _ := r.rdb.SMembers(ctx, tokenKey("tok-shared")).Result(); len(got) != 1 || got[0] != "did:plc:other" {
		t.Errorf("shared token index = %v", got)
	}
	if len(tokens(t, r, "did:plc:other")) != 1 {
		t.Error("other account's device was deleted")
	}
}

func jsonString(d *Device) (string, error) {
	b, err := json.Marshal(d)
	return string(b), err
}

// What the sweep goes by: the notifications-off clock starts at the first
// "off" and stops at "on"; an accepted push and a dead token are stamped.
func TestSweepFields(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	off, on := false, true
	device := func() *Device {
		t.Helper()
		d, err := r.Device(ctx, "did:plc:a", "phone")
		if err != nil || d == nil {
			t.Fatal("device missing", err)
		}
		return d
	}

	put(t, r, "did:plc:a", Device{ID: "phone", Token: "tok", Platform: "ios", NotificationsOn: &off, Checks: true})
	first := device().NotifOffSince
	if first == 0 || !device().Checks {
		t.Fatalf("off not recorded: %+v", device())
	}
	// Another "off", or a registration that doesn't say: the clock runs on.
	earlier := *device()
	earlier.NotifOffSince = first - 100
	data, _ := jsonString(&earlier)
	r.rdb.HSet(ctx, "devices:did:plc:a", "phone", data)
	put(t, r, "did:plc:a", Device{ID: "phone", Token: "tok", Platform: "ios", NotificationsOn: &off})
	put(t, r, "did:plc:a", Device{ID: "phone", Token: "tok", Platform: "ios"})
	// The checks flag is the latest registration's: a downgraded app
	// doesn't keep it.
	if d := device(); d.NotifOffSince != first-100 || d.Checks {
		t.Fatalf("clock restarted, or checks kept: %+v", d)
	}
	put(t, r, "did:plc:a", Device{ID: "phone", Token: "tok", Platform: "ios", NotificationsOn: &on})
	if device().NotifOffSince != 0 {
		t.Fatal("on didn't stop the clock")
	}

	if err := r.MarkPushed(ctx, "tok"); err != nil {
		t.Fatal(err)
	}
	pushed := device().PushedAt
	if pushed == 0 {
		t.Fatal("accepted push not recorded")
	}
	// Same token re-registered: kept. A new token: not pushed yet.
	put(t, r, "did:plc:a", Device{ID: "phone", Token: "tok", Platform: "ios"})
	if device().PushedAt != pushed {
		t.Fatal("pushedAt lost")
	}
	if err := r.RemoveByToken(ctx, "tok"); err != nil {
		t.Fatal(err)
	}
	if d := device(); d.Token != "" || d.DeadSince == 0 {
		t.Fatalf("dead token: %+v", d)
	}
	put(t, r, "did:plc:a", Device{ID: "phone", Token: "tok2", Platform: "ios"})
	if d := device(); d.DeadSince != 0 || d.PushedAt != 0 {
		t.Fatalf("new token kept old state: %+v", d)
	}
}

// A release isn't a rejection; any new registration means the app is
// there; a report stored meanwhile survives a registration.
func TestDeadStampAndMerge(t *testing.T) {
	r := testRegistry(t)
	ctx := context.Background()
	get := func(did string) *Device {
		t.Helper()
		d, err := r.Device(ctx, did, "phone")
		if err != nil || d == nil {
			t.Fatal("device missing", err)
		}
		return d
	}
	put(t, r, "did:plc:a", Device{ID: "phone", Token: "tok", Platform: "ios"})
	put(t, r, "did:plc:b", Device{ID: "phone", Token: "tok", Platform: "ios"})
	if err := r.RemoveTokenFor(ctx, "tok", "did:plc:b"); err != nil {
		t.Fatal(err)
	}
	if d := get("did:plc:b"); d.Token != "" || d.DeadSince != 0 {
		t.Fatalf("release stamped as rejected: %+v", d)
	}
	if err := r.RemoveByToken(ctx, "tok"); err != nil {
		t.Fatal(err)
	}
	if get("did:plc:a").DeadSince == 0 {
		t.Fatal("rejection not stamped")
	}
	// The app registers again, even without a token yet: not dead.
	put(t, r, "did:plc:a", Device{ID: "phone", Platform: "unifiedpush"})
	if d := get("did:plc:a"); d.DeadSince != 0 {
		t.Fatalf("still dead: %+v", d)
	}
	// A setting report, then a registration that doesn't say: kept.
	if _, err := r.SetNotifications(ctx, "did:plc:a", "phone", false); err != nil {
		t.Fatal(err)
	}
	put(t, r, "did:plc:a", Device{ID: "phone", Token: "up", Platform: "unifiedpush", P256dh: "k", Auth: "a"})
	if d := get("did:plc:a"); d.NotifOffSince == 0 || d.Token != "up" {
		t.Fatalf("report lost: %+v", d)
	}
}
