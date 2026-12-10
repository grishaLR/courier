package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
)

// sessions stands in for the oauth session store: token -> web.
type sessions map[string]bool

func (s sessions) live(context.Context, string) (map[string]bool, error) {
	m := map[string]bool{}
	for t, web := range s {
		m[registry.SessionHash(t)] = web
	}
	return m, nil
}
func (s sessions) end(_ context.Context, token string) error { delete(s, token); return nil }
func (s sessions) endHash(_ context.Context, _ string, h string) (bool, error) {
	for t := range s {
		if registry.SessionHash(t) == h {
			delete(s, t)
			return true, nil
		}
	}
	return false, nil
}

func deviceSetup(t *testing.T) (*Handlers, *registry.Registry, sessions) {
	t.Helper()
	reg := registry.New(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}))
	s := sessions{}
	h := New(reg, nil, nil, nil).WithSessionEnd(s.end).WithSessionList(s.live, s.endHash)
	return h, reg, s
}

// sessionAt is when call's session was made; zero (the default) is a
// session from before devices.
var sessionAt time.Time

// call runs a handler as did signed in with session, from install id.
func call(h http.HandlerFunc, method, path, body, did, session, id string, params ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if id != "" {
		r.Header.Set(DeviceHeader, id)
	}
	c := context.WithValue(r.Context(), authedDIDKey, did)
	c = context.WithValue(c, authedTokenKey, session)
	c = context.WithValue(c, sessionAtKey, sessionAt)
	if len(params) == 2 {
		rc := chi.NewRouteContext()
		rc.URLParams.Add(params[0], params[1])
		c = context.WithValue(c, chi.RouteCtxKey, rc)
	}
	w := httptest.NewRecorder()
	h(w, r.WithContext(c))
	return w
}

const me = "did:plc:me"

// Signing in on a second device keeps the first one's pushes; signing out
// of one removes only it, and the account stays.
func TestSignOutOneOfTwoDevices(t *testing.T) {
	h, reg, s := deviceSetup(t)
	ctx := context.Background()
	s["phone-s"], s["sim-s"] = false, false
	if w := call(h.Register, "POST", "/register", `{"deviceToken":"apns-phone","platform":"ios","deviceName":"iPhone"}`, me, "phone-s", "phone-install"); w.Code != 201 {
		t.Fatalf("register phone: %d %s", w.Code, w.Body)
	}
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-sim","platform":"ios"}`, me, "sim-s", "sim-install")
	if devs, _ := reg.Devices(ctx, me); len(devs) != 2 {
		t.Fatalf("devices: %+v", devs)
	}

	w := call(h.Unregister, "DELETE", "/unregister", "", me, "sim-s", "sim-install")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "signedOut") {
		t.Fatalf("sign-out: %d %s", w.Code, w.Body)
	}
	devs, _ := reg.Devices(ctx, me)
	if len(devs) != 1 || devs[0].ID != "phone-install" {
		t.Fatalf("after sign-out: %+v", devs)
	}
	if _, err := reg.GetUser(ctx, me); err != nil {
		t.Fatal("account deleted while still signed in on the phone")
	}
	if _, ok := s["sim-s"]; ok {
		t.Fatal("session not ended")
	}

	// The last device signing out deletes the account.
	w = call(h.Unregister, "DELETE", "/unregister", "", me, "phone-s", "phone-install")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "unregistered") {
		t.Fatalf("last sign-out: %d %s", w.Code, w.Body)
	}
	if _, err := reg.GetUser(ctx, me); err == nil {
		t.Fatal("account kept after the last sign-out")
	}
}

// An older app sends no install ID: its session finds its device.
func TestOlderAppSignOutRemovesItsDevice(t *testing.T) {
	h, reg, s := deviceSetup(t)
	ctx := context.Background()
	s["old-s"], s["new-s"] = false, false
	call(h.Register, "POST", "/register", `{"deviceToken":"fcm-old","platform":"android"}`, me, "old-s", "")
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-new","platform":"ios"}`, me, "new-s", "new-install")
	call(h.Unregister, "DELETE", "/unregister", "", me, "old-s", "")
	devs, _ := reg.Devices(ctx, me)
	if len(devs) != 1 || devs[0].Token != "apns-new" {
		t.Fatalf("devices: %+v", devs)
	}
}

// The list says which device is asking; another one can be removed (and
// signed out), the asking one can't.
func TestListAndRemoveDevices(t *testing.T) {
	h, reg, s := deviceSetup(t)
	ctx := context.Background()
	s["phone-s"], s["tablet-s"] = false, false
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-phone","platform":"ios","deviceName":"iPhone"}`, me, "phone-s", "phone-install")
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-tablet","platform":"ios","deviceName":"iPad"}`, me, "tablet-s", "tablet-install")

	w := call(h.ListDevices, "GET", "/devices", "", me, "phone-s", "phone-install")
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, `"id":"phone-install","name":"iPhone","platform":"ios","canPush":true`) ||
		!strings.Contains(body, `"current":true`) || strings.Contains(body, "apns-") {
		t.Fatalf("list: %d %s", w.Code, body)
	}

	if w := call(h.RemoveDevice, "DELETE", "/devices/phone-install", "", me, "phone-s", "phone-install", "id", "phone-install"); w.Code != 409 {
		t.Fatalf("removing self: %d", w.Code)
	}
	if w := call(h.RemoveDevice, "DELETE", "/devices/tablet-install", "", me, "phone-s", "phone-install", "id", "tablet-install"); w.Code != 200 {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	if devs, _ := reg.Devices(ctx, me); len(devs) != 1 {
		t.Fatalf("devices: %+v", devs)
	}
	if _, gone := s["tablet-s"]; gone {
		t.Fatalf("sessions: %v", s)
	}
	if _, ok := s["phone-s"]; !ok {
		t.Fatalf("sessions: %v", s)
	}
	if w := call(h.RemoveDevice, "DELETE", "/devices/nope", "", me, "phone-s", "phone-install", "id", "nope"); w.Code != 404 {
		t.Fatalf("unknown device: %d", w.Code)
	}
}

// A phone from before devices existed (one token per account, no session
// link), on an older app that sends no install ID: signing out finds its
// device, and a tablet signed in since keeps the account.
func TestMigratedDeviceSignsOut(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	s := sessions{}
	h := New(reg, nil, nil, nil).WithSessionEnd(s.end).WithSessionList(s.live, s.endHash).
		WithDevicesSince(time.Now())
	ctx := context.Background()
	rdb.HSet(ctx, "user:"+me, "did", me, "deviceToken", "fcm-legacy", "platform", "android")
	rdb.SAdd(ctx, "token_dids:fcm-legacy", me)
	s["phone-s"], s["tablet-s"] = false, false
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-tablet","platform":"ios"}`, me, "tablet-s", "tablet-install")
	if devs, _ := reg.Devices(ctx, me); len(devs) != 2 {
		t.Fatalf("devices: %+v", devs)
	}

	// Its token refresh updates that device, not a second one.
	if w := call(h.UpdateDeviceToken, "PUT", "/device-token", `{"deviceToken":"fcm-new","platform":"android"}`, me, "phone-s", ""); w.Code != 200 {
		t.Fatalf("refresh: %d %s", w.Code, w.Body)
	}
	if devs, _ := reg.Devices(ctx, me); len(devs) != 2 {
		t.Fatalf("refresh made another device: %+v", devs)
	}

	w := call(h.Unregister, "DELETE", "/unregister", "", me, "phone-s", "")
	if !strings.Contains(w.Body.String(), "signedOut") {
		t.Fatalf("sign-out: %d %s", w.Code, w.Body)
	}
	devs, _ := reg.Devices(ctx, me)
	if len(devs) != 1 || devs[0].ID != "tablet-install" {
		t.Fatalf("phone kept: %+v", devs)
	}
}

// The last device signing out deletes the data even when an app deleted
// without signing out left its session behind; a web sign-in keeps it.
func TestLastDeviceSignOut(t *testing.T) {
	h, reg, s := deviceSetup(t)
	ctx := context.Background()
	s["phone-s"], s["deleted-app-s"] = false, false
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-phone","platform":"ios"}`, me, "phone-s", "phone-install")
	call(h.Unregister, "DELETE", "/unregister", "", me, "phone-s", "phone-install")
	if _, err := reg.GetUser(ctx, me); err == nil {
		t.Fatal("a leftover app session kept the account")
	}

	s["phone-s"], s["web-s"] = false, true
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-phone","platform":"ios"}`, me, "phone-s", "phone-install")
	w := call(h.Unregister, "DELETE", "/unregister", "", me, "phone-s", "phone-install")
	if !strings.Contains(w.Body.String(), "signedOut") {
		t.Fatalf("with a web session: %s", w.Body)
	}
	if _, err := reg.GetUser(ctx, me); err != nil {
		t.Fatal("deleted while signed in on the web")
	}
}

// Not knowing who else is signed in, sign-out still works and keeps the data.
func TestSignOutWhenSessionsUnknown(t *testing.T) {
	reg := registry.New(redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()}))
	s := sessions{"phone-s": false}
	failing := func(context.Context, string) (map[string]bool, error) { return nil, context.DeadlineExceeded }
	h := New(reg, nil, nil, nil).WithSessionEnd(s.end).WithSessionList(failing, s.endHash)
	ctx := context.Background()
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-phone","platform":"ios"}`, me, "phone-s", "phone-install")
	w := call(h.Unregister, "DELETE", "/unregister", "", me, "phone-s", "phone-install")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "signedOut") {
		t.Fatalf("sign-out: %d %s", w.Code, w.Body)
	}
	if devs, _ := reg.Devices(ctx, me); len(devs) != 0 {
		t.Fatalf("device kept: %+v", devs)
	}
	if _, err := reg.GetUser(ctx, me); err != nil {
		t.Fatal("deleted without knowing")
	}
}

// A long name is cut between characters, on every path.
func TestDeviceNameIsShortened(t *testing.T) {
	h, reg, s := deviceSetup(t)
	s["phone-s"] = false
	name := strings.Repeat("a", 63) + "📱📱"
	call(h.UpdateDeviceToken, "PUT", "/device-token", `{"deviceToken":"fcm-1","deviceName":"`+name+`"}`, me, "phone-s", "phone-install")
	d, _ := reg.Device(context.Background(), me, "phone-install")
	if d == nil || d.Name != strings.Repeat("a", 63)+"📱" {
		t.Fatalf("device: %+v", d)
	}
}

// A device signed in since devices went live, on an older app, is another
// device: its token doesn't take over the phone's device from before.
func TestNewSessionDoesNotClaimOldDevice(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	s := sessions{"phone-s": false, "second-s": false}
	h := New(reg, nil, nil, nil).WithSessionEnd(s.end).WithSessionList(s.live, s.endHash).
		WithDevicesSince(time.Now().Add(-time.Hour))
	ctx := context.Background()
	rdb.HSet(ctx, "user:"+me, "did", me, "deviceToken", "fcm-phone", "platform", "android")
	rdb.SAdd(ctx, "token_dids:fcm-phone", me)

	sessionAt = time.Now()
	defer func() { sessionAt = time.Time{} }()
	call(h.UpdateDeviceToken, "PUT", "/device-token", `{"deviceToken":"fcm-second","platform":"android"}`, me, "second-s", "")
	// Lookups never claim either.
	call(h.ListDevices, "GET", "/devices", "", me, "second-s", "")
	devs, _ := reg.Devices(ctx, me)
	if len(devs) != 2 {
		t.Fatalf("devices: %+v", devs)
	}
	for _, d := range devs {
		if d.ID == registry.TokenDeviceID("fcm-phone") && (d.Token != "fcm-phone" || d.Session != "") {
			t.Fatalf("phone's device taken: %+v", d)
		}
	}
}

// The app's report of its notification setting reaches the device.
func TestNotificationsReport(t *testing.T) {
	h, reg, s := deviceSetup(t)
	s["phone-s"] = false
	call(h.UpdateDeviceToken, "PUT", "/device-token", `{"deviceToken":"apns-1","platform":"ios","notificationsOn":false,"checks":true}`, me, "phone-s", "phone-install")
	d, _ := reg.Device(context.Background(), me, "phone-install")
	if d == nil || d.NotifOffSince == 0 || !d.Checks {
		t.Fatalf("device: %+v", d)
	}
	call(h.UpdateDeviceToken, "PUT", "/device-token", `{"deviceToken":"apns-1","platform":"ios","notificationsOn":true}`, me, "phone-s", "phone-install")
	if d, _ := reg.Device(context.Background(), me, "phone-install"); d.NotifOffSince != 0 {
		t.Fatalf("still off: %+v", d)
	}
}

// A device reports its setting on its own, token or not.
func TestSetCurrentNotifications(t *testing.T) {
	h, reg, s := deviceSetup(t)
	ctx := context.Background()
	s["phone-s"] = false
	call(h.Register, "POST", "/register", `{"deviceToken":"","platform":"unifiedpush"}`, me, "phone-s", "phone-install")
	if w := call(h.SetCurrentNotifications, "PUT", "/devices/current", `{"notificationsOn":false}`, me, "phone-s", "phone-install"); w.Code != 200 {
		t.Fatalf("off: %d %s", w.Code, w.Body)
	}
	d, _ := reg.Device(ctx, me, "phone-install")
	if d == nil || d.NotifOffSince == 0 {
		t.Fatalf("device: %+v", d)
	}
	call(h.SetCurrentNotifications, "PUT", "/devices/current", `{"notificationsOn":true}`, me, "phone-s", "phone-install")
	if d, _ := reg.Device(ctx, me, "phone-install"); d.NotifOffSince != 0 {
		t.Fatalf("still off: %+v", d)
	}
	if w := call(h.SetCurrentNotifications, "PUT", "/devices/current", `{"notificationsOn":true}`, me, "phone-s", "other-install"); w.Code != 404 {
		t.Fatalf("unknown device: %d", w.Code)
	}
	if w := call(h.SetCurrentNotifications, "PUT", "/devices/current", `{}`, me, "phone-s", "phone-install"); w.Code != 400 {
		t.Fatalf("no value: %d", w.Code)
	}
}

// An action tap marks the device active; registering again keeps it.
func TestMarkCurrentActive(t *testing.T) {
	h, reg, s := deviceSetup(t)
	ctx := context.Background()
	s["phone-s"] = false
	call(h.Register, "POST", "/register", `{"deviceToken":"tok","platform":"ios"}`, me, "phone-s", "phone-install")
	if w := call(h.MarkCurrentActive, "POST", "/devices/current/active", ``, me, "phone-s", "phone-install"); w.Code != 204 {
		t.Fatalf("active: %d %s", w.Code, w.Body)
	}
	d, _ := reg.Device(ctx, me, "phone-install")
	if d == nil || d.ActiveAt == 0 {
		t.Fatalf("device: %+v", d)
	}
	call(h.Register, "POST", "/register", `{"deviceToken":"tok2","platform":"ios"}`, me, "phone-s", "phone-install")
	if d2, _ := reg.Device(ctx, me, "phone-install"); d2.ActiveAt != d.ActiveAt {
		t.Fatalf("registering again lost it: %+v", d2)
	}
	if w := call(h.ListDevices, "GET", "/devices", ``, me, "phone-s", "phone-install"); !strings.Contains(w.Body.String(), `"activeAt"`) {
		t.Fatalf("not listed: %s", w.Body)
	}
	if w := call(h.MarkCurrentActive, "POST", "/devices/current/active", ``, me, "phone-s", "other-install"); w.Code != 404 {
		t.Fatalf("unknown device: %d", w.Code)
	}
}
