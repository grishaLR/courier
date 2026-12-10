package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
)

// sessions stands in for the oauth session store.
type sessions map[string]bool

func (s sessions) live(context.Context, string) (int, error) { return len(s), nil }
func (s sessions) end(_ context.Context, token string) error  { delete(s, token); return nil }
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

// call runs a handler as did signed in with session, from install id.
func call(h http.HandlerFunc, method, path, body, did, session, id string, params ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if id != "" {
		r.Header.Set(DeviceHeader, id)
	}
	c := context.WithValue(r.Context(), authedDIDKey, did)
	c = context.WithValue(c, authedTokenKey, session)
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
	s["phone-s"], s["sim-s"] = true, true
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
	if s["sim-s"] {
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
	s["old-s"], s["new-s"] = true, true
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
	s["phone-s"], s["tablet-s"] = true, true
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
	if s["tablet-s"] || !s["phone-s"] {
		t.Fatalf("sessions: %v", s)
	}
	if w := call(h.RemoveDevice, "DELETE", "/devices/nope", "", me, "phone-s", "phone-install", "id", "nope"); w.Code != 404 {
		t.Fatalf("unknown device: %d", w.Code)
	}
}
