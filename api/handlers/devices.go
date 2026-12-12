package handlers

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/grishalr/courier-social/internal/push"
	"github.com/grishalr/courier-social/internal/registry"
)

// DeviceHeader carries the app install's own ID on every request. Apps up
// to 1.0.9 don't send it; their session or token stands in.
const DeviceHeader = "X-Courier-Device"

var deviceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// deviceID is the install ID the request carries, or "".
func deviceID(r *http.Request) string {
	id := r.Header.Get(DeviceHeader)
	if !deviceIDPattern.MatchString(id) {
		return ""
	}
	return id
}

// CurrentDevice is the device making the request: by its install ID, or
// for older apps the device its session registered. Nil when unknown.
func (h *Handlers) CurrentDevice(r *http.Request) *registry.Device {
	did := AuthedDID(r)
	if did == "" {
		return nil
	}
	if id := deviceID(r); id != "" {
		d, _ := h.reg.Device(r.Context(), did, id)
		return d
	}
	d, _ := h.reg.DeviceBySession(r.Context(), did, registry.SessionHash(authedToken(r)))
	return d
}

// sessionDevice is the device this request's session registered. A
// session from before devices went live, with none of its own, claims the
// account's device from then (an older app's phone signing out or changing
// its token before registering again). A newer session never does: it's
// another device.
func (h *Handlers) sessionDevice(r *http.Request, did string) *registry.Device {
	ctx := r.Context()
	hash := registry.SessionHash(authedToken(r))
	if d, _ := h.reg.DeviceBySession(ctx, did, hash); d != nil {
		return d
	}
	at, _ := ctx.Value(sessionAtKey).(time.Time)
	if h.devicesSince.IsZero() || !at.Before(h.devicesSince) {
		return nil
	}
	d, err := h.reg.ClaimLegacyDevice(ctx, did, hash)
	if err != nil {
		log.Printf("devices: claim for %s: %v", did, err)
	}
	return d
}

// putDevice stores where this device wants its pushes. Without an install
// ID (older apps) the device is the one this session registered, else the
// token names it. With neither there's nothing to store. platform, when
// set, overrides t.Platform (a token-only update from an older app).
func (h *Handlers) putDevice(r *http.Request, did string, t pushTarget, platform string) error {
	if platform == "" {
		platform = t.Platform
	}
	id := deviceID(r)
	session := registry.SessionHash(authedToken(r))
	if id == "" {
		if d := h.sessionDevice(r, did); d != nil {
			id = d.ID
		} else if t.DeviceToken != "" {
			id = registry.TokenDeviceID(t.DeviceToken)
		} else {
			return nil
		}
	}
	p256dh, auth := t.keys()
	return h.reg.PutDevice(r.Context(), did, registry.Device{
		ID:       id,
		Token:    t.DeviceToken,
		Platform: platform,
		P256dh:   p256dh,
		Auth:     auth,
		Name:     shortName(t.DeviceName),
		Session:  session,

		NotificationsOn: t.NotificationsOn,
		Checks:          t.Checks,
	})
}

// shortName keeps a device name to 64 characters, cut between characters.
func shortName(name string) string {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) <= 64 {
		return name
	}
	return string([]rune(name)[:64])
}

// PUT /device-token: this device's push token changed, or it switched
// transport (FCM ↔ UnifiedPush). An empty token means "no push transport
// right now".
func (h *Handlers) UpdateDeviceToken(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var req pushTarget
	if err := decodeBody(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if req.Platform == "" && isAPNsToken(req.DeviceToken) {
		// iOS clients up to 1.0.7 send only the token. An APNs token is
		// plain hex, which an FCM token never is, so it says which
		// platform it's for.
		req.Platform = "ios"
	}
	platform := ""
	if req.Platform == "" {
		// Older Android clients send only a rotated token for their
		// existing platform.
		if req.DeviceToken == "" {
			httpError(w, http.StatusBadRequest, "deviceToken is required")
			return
		}
		platform = "android"
		if d := h.CurrentDevice(r); d != nil && d.Platform != "" {
			// An FCM token stored as a UnifiedPush endpoint would fail
			// the next send and be cleared, so refuse; the client must
			// name its platform.
			if d.Platform == push.PlatformUnifiedPush {
				httpError(w, http.StatusConflict, "this device delivers through UnifiedPush; send platform with the token")
				return
			}
			platform = d.Platform
		}
		if len(req.DeviceToken) > 4096 {
			httpError(w, http.StatusBadRequest, "deviceToken too long")
			return
		}
	} else if err := h.validate(&req, true); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.putDevice(r, did, req, platform); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to update token")
		return
	}
	log.Printf("token refresh: %s → %s… (%s)", did, push.TokenPrefix(req.DeviceToken), req.Platform)
	jsonResp(w, http.StatusOK, map[string]string{"status": "updated"})
}

// DELETE /unregister: sign this device out. Its pushes stop and its
// session ends. When no other device and no web session is still signed
// in, everything stored for the account is deleted, as the privacy policy
// promises.
func (h *Handlers) Unregister(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	ctx := r.Context()
	token := authedToken(r)
	mine := registry.SessionHash(token)

	// This device: by its install ID, or the one its session registered
	// (an older app; possibly the device from before devices existed).
	gone := map[string]bool{}
	if id := deviceID(r); id != "" {
		if d, _ := h.reg.Device(ctx, did, id); d != nil {
			gone[d.ID] = true
		}
	}
	if d := h.sessionDevice(r, did); d != nil {
		gone[d.ID] = true
	}
	devs, err := h.reg.Devices(ctx, did)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to sign out")
		return
	}

	// Decide before changing anything, so a failure can be retried.
	keep := false
	if h.liveSessions != nil {
		live, err := h.liveSessions(ctx, did)
		if err != nil {
			// Not knowing, keep the data: the device still signs out.
			log.Printf("sign-out: sessions of %s: %v", did, err)
			keep = true
		}
		for hash, web := range live {
			if web && hash != mine {
				keep = true // signed in on courier.social
			}
		}
		for _, d := range devs {
			if gone[d.ID] || d.Session == mine {
				continue
			}
			// Another device that can still get pushes, or is still
			// signed in, keeps the account. One deleted without signing
			// out drops away when its token dies and its session expires.
			if _, signedIn := live[d.Session]; d.CanPush() || (d.Session != "" && signedIn) {
				keep = true
			}
		}
	}

	if !keep {
		if err := h.reg.Unregister(ctx, did); err != nil {
			httpError(w, http.StatusInternalServerError, "failed to unregister")
			return
		}
		if h.onRemove != nil {
			h.onRemove(did)
		}
	} else {
		for id := range gone {
			if _, err := h.reg.RemoveDevice(ctx, did, id); err != nil {
				httpError(w, http.StatusInternalServerError, "failed to sign out")
				return
			}
		}
		if err := h.reg.RemoveSessionDevices(ctx, did, mine); err != nil {
			httpError(w, http.StatusInternalServerError, "failed to sign out")
			return
		}
	}
	// The session ends last: until here, a retry still works.
	if h.endSession != nil && token != "" {
		if err := h.endSession(ctx, token); err != nil {
			log.Printf("sign-out: end session for %s: %v", did, err)
		}
	}
	if keep {
		log.Printf("sign-out: %s, still signed in elsewhere", did)
		jsonResp(w, http.StatusOK, map[string]string{"status": "signedOut"})
		return
	}
	jsonResp(w, http.StatusOK, map[string]string{"status": "unregistered"})
}

type deviceView struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Platform string `json:"platform"`
	CanPush  bool   `json:"canPush"`
	AddedAt  int64  `json:"addedAt"`
	LastSeen int64  `json:"lastSeen"`
	// ActiveAt: last expanded a notification or tapped one of its actions
	// (0: never).
	ActiveAt int64 `json:"activeAt,omitempty"`
	// Current: the device asking.
	Current bool `json:"current"`
}

// GET /devices: where this account's pushes go.
func (h *Handlers) ListDevices(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	devs, err := h.reg.Devices(r.Context(), did)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "couldn't read your devices")
		return
	}
	cur := h.CurrentDevice(r)
	out := make([]deviceView, 0, len(devs))
	for _, d := range devs {
		out = append(out, deviceView{
			ID: d.ID, Name: d.Name, Platform: d.Platform, CanPush: d.CanPush(),
			AddedAt: d.AddedAt, LastSeen: d.LastSeen, ActiveAt: d.ActiveAt,
			Current: cur != nil && cur.ID == d.ID,
		})
	}
	jsonResp(w, http.StatusOK, map[string]interface{}{"devices": out, "max": registry.MaxDevices})
}

// DELETE /devices/{id}: stop pushing to another of the account's devices
// and sign it out (a lost phone, an old simulator). The device asking
// signs out instead.
func (h *Handlers) RemoveDevice(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id := chi.URLParam(r, "id")
	if cur := h.CurrentDevice(r); cur != nil && cur.ID == id {
		httpError(w, http.StatusConflict, "that's this device; sign out instead")
		return
	}
	d, err := h.reg.RemoveDevice(r.Context(), did, id)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "couldn't remove it")
		return
	}
	if d == nil {
		httpError(w, http.StatusNotFound, "no such device")
		return
	}
	if h.endSessionHash != nil && d.Session != "" && d.Session != registry.SessionHash(authedToken(r)) {
		if _, err := h.endSessionHash(r.Context(), did, d.Session); err != nil {
			log.Printf("devices: end session of %s for %s: %v", id, did, err)
		}
	}
	jsonResp(w, http.StatusOK, map[string]string{"status": "removed"})
}

// PUT /devices/current: the device asking reports whether it lets Courier
// show notifications, token or not (a phone with no push token yet still
// says when they're turned on). 404 if the server doesn't know the device.
func (h *Handlers) SetCurrentNotifications(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var req struct {
		NotificationsOn *bool `json:"notificationsOn"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req); err != nil || req.NotificationsOn == nil {
		httpError(w, http.StatusBadRequest, "notificationsOn required")
		return
	}
	d := h.CurrentDevice(r)
	if d == nil {
		httpError(w, http.StatusNotFound, "unknown device")
		return
	}
	ok, err := h.reg.SetNotifications(r.Context(), did, d.ID, *req.NotificationsOn)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to save")
		return
	}
	if !ok {
		httpError(w, http.StatusNotFound, "unknown device")
		return
	}
	jsonResp(w, http.StatusOK, map[string]bool{"notificationsOn": *req.NotificationsOn})
}

// POST /devices/current/active: someone used one of this device's
// notifications in the app (tapped one of its actions). Counts as using
// Courier on this device; shown in Your Devices.
func (h *Handlers) MarkCurrentActive(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	d := h.CurrentDevice(r)
	if d == nil {
		httpError(w, http.StatusNotFound, "unknown device")
		return
	}
	ok, err := h.reg.MarkActive(r.Context(), did, d.ID)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to save")
		return
	}
	if !ok {
		httpError(w, http.StatusNotFound, "unknown device")
		return
	}
	h.repairHandle(r, did)
	w.WriteHeader(http.StatusNoContent)
}

// repairHandle replaces a DID stored as the account's handle (left by
// Android sign-ins before 1.1.5) with its real handle, when one is known.
// Called as an app opens, so such accounts heal on their own.
func (h *Handlers) repairHandle(r *http.Request, did string) {
	u, err := h.reg.GetUser(r.Context(), did)
	if err != nil || isHandle(u.Handle) {
		return
	}
	if handle := h.handleFor(r, did, ""); isHandle(handle) {
		if err := h.reg.SetHandle(r.Context(), did, handle); err != nil {
			log.Printf("repair handle of %s: %v", did, err)
		}
	}
}
