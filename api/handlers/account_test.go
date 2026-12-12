package handlers

import (
	"context"
	"strings"
	"testing"
)

// Deleting removes the account at once, though another phone and a browser
// are still signed in (signing out would have kept it), and ends every one
// of those sign-ins.
func TestDeleteAccountRemovesEverythingEverywhere(t *testing.T) {
	h, reg, s := deviceSetup(t)
	ctx := context.Background()
	s["phone-s"], s["tablet-s"], s["web-s"] = false, false, true
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-phone","platform":"ios"}`, me, "phone-s", "phone-install")
	call(h.Register, "POST", "/register", `{"deviceToken":"apns-tablet","platform":"ios"}`, me, "tablet-s", "tablet-install")

	w := call(h.DeleteAccount, "DELETE", "/account", "", me, "phone-s", "phone-install")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "deleted") {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if _, err := reg.GetUser(ctx, me); err == nil {
		t.Fatal("account kept")
	}
	if devs, _ := reg.Devices(ctx, me); len(devs) != 0 {
		t.Fatalf("devices kept: %+v", devs)
	}
	if len(s) != 0 {
		t.Fatalf("sign-ins left: %v", s)
	}
}

func TestDeleteAccountNeedsSignIn(t *testing.T) {
	h, _, _ := deviceSetup(t)
	if w := call(h.DeleteAccount, "DELETE", "/account", "", "", "", ""); w.Code != 401 {
		t.Fatalf("got %d", w.Code)
	}
}
