package handlers

import (
	"testing"

	"github.com/grishalr/courier-social/internal/push"
)

func TestPushTargetValidate(t *testing.T) {
	keys := &push.WebPushKeys{P256dh: "BPkey", Auth: "authsecret"}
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
