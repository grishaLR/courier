package handlers

import (
	"log"
	"net/http"
	"regexp"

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
		if d, _ := h.reg.DeviceBySession(r.Context(), did, session); d != nil {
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
		Name:     t.DeviceName,
		Session:  session,
	})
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
// session ends. When it was the account's last session, everything stored
// for the account is deleted, as the privacy policy promises.
func (h *Handlers) Unregister(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	ctx := r.Context()
	token := authedToken(r)
	if id := deviceID(r); id != "" {
		if _, err := h.reg.RemoveDevice(ctx, did, id); err != nil {
			httpError(w, http.StatusInternalServerError, "failed to sign out")
			return
		}
	}
	if err := h.reg.RemoveSessionDevices(ctx, did, registry.SessionHash(token)); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to sign out")
		return
	}
	if h.endSession != nil && token != "" {
		if err := h.endSession(ctx, token); err != nil {
			log.Printf("sign-out: end session for %s: %v", did, err)
		}
	}

	left := 0
	if h.liveSessions != nil {
		n, err := h.liveSessions(ctx, did)
		if err != nil {
			// Not knowing, keep the data: the device is signed out either way.
			log.Printf("sign-out: count sessions for %s: %v", did, err)
			httpError(w, http.StatusInternalServerError, "failed to sign out")
			return
		}
		left = n
	}
	if left > 0 {
		log.Printf("sign-out: %s, %d session(s) left", did, left)
		jsonResp(w, http.StatusOK, map[string]string{"status": "signedOut"})
		return
	}

	if err := h.reg.Unregister(ctx, did); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to unregister")
		return
	}
	if h.onRemove != nil {
		h.onRemove(did)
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
			AddedAt: d.AddedAt, LastSeen: d.LastSeen,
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
