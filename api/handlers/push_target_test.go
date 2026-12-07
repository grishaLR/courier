package handlers

import (
	"testing"

	"context"
	"github.com/alicebob/miniredis/v2"
	"github.com/grishalr/courier-social/internal/push"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
	"net/http/httptest"
	"strings"
)

func TestPushTargetValidate(t *testing.T) {
	// A real P-256 public key and a 16-byte auth secret, base64url.
	keys := &push.WebPushKeys{
		P256dh: "BNcRdreALRFXTkOOUHK1EtK2wtaz5Ry4YfYCA_0QTpQtUbVlUls0VJXg7A8u-Ts1XbjhazAkj7I99e8QcYP7DkM",
		Auth:   "tBHItJI5svbpez7KI4CCXg",
	}
	badKeys := &push.WebPushKeys{P256dh: "BPkey", Auth: "authsecret"}
	shortAuth := &push.WebPushKeys{P256dh: keys.P256dh, Auth: "c2hvcnQ"}
	on := (&Handlers{}).WithUnifiedPush("vapidpub")
	off := &Handlers{}

	cases := []struct {
		name       string
		h          *Handlers
		t          pushTarget
		allowEmpty bool
		ok         bool
	}{
		{"fcm token", off, pushTarget{DeviceToken: "fcmtok", Platform: "android"}, false, true},
		{"ios token", off, pushTarget{DeviceToken: "apnstok", Platform: "ios"}, false, true},
		{"empty token allowed on register", off, pushTarget{Platform: "android"}, true, true},
		{"empty token rejected", off, pushTarget{Platform: "android"}, false, false},
		{"bad platform", on, pushTarget{DeviceToken: "x", Platform: "web"}, false, false},
		{"up disabled on server", off, pushTarget{DeviceToken: "https://ntfy.sh/up1", Platform: "unifiedpush", PushKeys: keys}, false, false},
		{"up ok", on, pushTarget{DeviceToken: "https://ntfy.sh/up1", Platform: "unifiedpush", PushKeys: keys}, false, true},
		{"up keys not a P-256 point", on, pushTarget{DeviceToken: "https://ntfy.sh/up1", Platform: "unifiedpush", PushKeys: badKeys}, false, false},
		{"up auth wrong length", on, pushTarget{DeviceToken: "https://ntfy.sh/up1", Platform: "unifiedpush", PushKeys: shortAuth}, false, false},
		{"up without keys", on, pushTarget{DeviceToken: "https://ntfy.sh/up1", Platform: "unifiedpush"}, false, false},
		{"up private endpoint", on, pushTarget{DeviceToken: "https://10.0.0.1/up", Platform: "unifiedpush", PushKeys: keys}, false, false},
		{"up http endpoint", on, pushTarget{DeviceToken: "http://ntfy.sh/up1", Platform: "unifiedpush", PushKeys: keys}, false, false},
		{"up cleared", on, pushTarget{Platform: "unifiedpush"}, true, true},
		{"up cleared, server has up off", off, pushTarget{Platform: "unifiedpush"}, true, true},
	}
	for _, c := range cases {
		tgt := c.t
		err := c.h.validate(&tgt, c.allowEmpty)
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v, want ok=%v", c.name, err, c.ok)
		}
	}

	// Keys sent with an FCM token are dropped rather than stored.
	fcm := pushTarget{DeviceToken: "fcmtok", Platform: "android", PushKeys: keys}
	if err := on.validate(&fcm, false); err != nil || fcm.PushKeys != nil {
		t.Errorf("fcm target kept push keys: %+v err=%v", fcm, err)
	}
}

func TestIsAPNsToken(t *testing.T) {
	for token, want := range map[string]bool{
		"45cd71f0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c":      true,  // 32 bytes, hex
		"45CD71F0A1B2C3D4E5F60718293A4B5C6D7E8F90A1B2C3D4E5F60718293A4B5C":      true,  // upper-case hex
		"dGVzdA:APA91bH-x_yZ12345678901234567890123456789012345678901234567890": false, // FCM
		"https://push.example/endpoint":                                         false, // UnifiedPush endpoint
		"abc":                                                                   false,
		"45cd71f0a1b2c3d4e5f60718293a4b5":                                       false, // odd length
	} {
		if got := isAPNsToken(token); got != want {
			t.Errorf("%q: got %v", token, got)
		}
	}
}

// An iPhone refreshing its token without naming a platform, for an account
// last registered from Android, is switched to iOS: its APNs token mustn't
// go to FCM.
func TestTokenRefreshFromIPhoneSwitchesAndroidAccountToIOS(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	reg := registry.New(rdb)
	ctx := context.Background()
	const did = "did:plc:me"
	if err := reg.Register(ctx, &registry.User{DID: did, DeviceToken: "fcm:APA91b-old", Platform: "android"}); err != nil {
		t.Fatal(err)
	}
	h := New(reg, nil, nil, nil)
	apns := strings.Repeat("45cd71f0", 8)
	for _, body := range []string{
		`{"deviceToken":"` + apns + `"}`,
	} {
		r := httptest.NewRequest("PUT", "/device-token", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), authedDIDKey, did))
		w := httptest.NewRecorder()
		h.UpdateDeviceToken(w, r)
		if w.Code != 200 {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
	}
	u, err := reg.GetUser(ctx, did)
	if err != nil || u.Platform != "ios" || u.DeviceToken != apns {
		t.Fatalf("got %+v, %v", u, err)
	}

	// An Android client rotating its FCM token without a platform keeps
	// working as before.
	reg.Register(ctx, &registry.User{DID: did, DeviceToken: "fcm:APA91b-old", Platform: "android"})
	r := httptest.NewRequest("PUT", "/device-token", strings.NewReader(`{"deviceToken":"fcm:APA91b-new"}`))
	r = r.WithContext(context.WithValue(r.Context(), authedDIDKey, did))
	h.UpdateDeviceToken(httptest.NewRecorder(), r)
	if u, _ := reg.GetUser(ctx, did); u.Platform != "android" || u.DeviceToken != "fcm:APA91b-new" {
		t.Fatalf("android rotation: %+v", u)
	}
}
