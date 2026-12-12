package handlers

import (
	"context"
	"testing"
)

func storedHandle(t *testing.T, h *Handlers) string {
	t.Helper()
	u, err := h.reg.GetUser(context.Background(), me)
	if err != nil {
		t.Fatal(err)
	}
	return u.Handle
}

// A register that doesn't say the handle (Android before 1.1.5) keeps the
// one stored, instead of replacing it with the DID.
func TestRegisterWithoutHandleKeepsTheStoredOne(t *testing.T) {
	h, _, s := deviceSetup(t)
	s["phone-s"], s["android-s"] = false, false
	call(h.Register, "POST", "/register", `{"handle":"me.test","deviceToken":"apns-1","platform":"ios"}`, me, "phone-s", "phone")
	call(h.Register, "POST", "/register", `{"deviceToken":"fcm-1","platform":"android"}`, me, "android-s", "android")
	if got := storedHandle(t, h); got != "me.test" {
		t.Fatalf("handle: %q", got)
	}
}

// A DID or a leading "@" from the app is never stored as the handle, and
// it is stored in lower case.
func TestRegisterCleansTheAppsHandle(t *testing.T) {
	h, _, s := deviceSetup(t)
	s["a"] = false
	call(h.Register, "POST", "/register", `{"handle":"@New.Test","deviceToken":"fcm-1","platform":"android"}`, me, "a", "android")
	if got := storedHandle(t, h); got != "new.test" {
		t.Fatalf("handle: %q", got)
	}
	call(h.Register, "POST", "/register", `{"handle":"did:plc:me","deviceToken":"fcm-1","platform":"android"}`, me, "a", "android")
	if got := storedHandle(t, h); got != "new.test" {
		t.Fatalf("a DID replaced it: %q", got)
	}
}

// With nothing else, the profile lookup finds it; only without that is it
// the DID. An app opening heals a DID left before.
func TestHandleLookupAndRepair(t *testing.T) {
	h, _, s := deviceSetup(t)
	s["a"] = false
	call(h.Register, "POST", "/register", `{"deviceToken":"fcm-1","platform":"android"}`, me, "a", "android")
	if got := storedHandle(t, h); got != me {
		t.Fatalf("no handle anywhere: %q", got)
	}

	h.WithHandleLookup(func(context.Context, string) string { return "found.test" })
	if w := call(h.MarkCurrentActive, "POST", "/devices/current/active", "", me, "a", "android"); w.Code != 204 {
		t.Fatalf("active: %d %s", w.Code, w.Body)
	}
	if got := storedHandle(t, h); got != "found.test" {
		t.Fatalf("repaired: %q", got)
	}
}
