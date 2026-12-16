package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/grishalr/courier-social/internal/push"
	"github.com/grishalr/courier-social/internal/registry"
)

type Handlers struct {
	reg        *registry.Registry
	resolveDID func(handle string) (string, error)
	onRegister func(did string) // callback to add DID to watcher
	onRemove   func(did string) // callback to remove DID from watcher

	vapidPublicKey string // non-empty when the server can deliver UnifiedPush
	// blueskyConnected says whether an account let Courier read its
	// Bluesky notifications: only those say a like came through a repost.
	blueskyConnected func(ctx context.Context, did string) bool
	// endSession deletes a session; Unregister ends the one it was called with.
	endSession func(ctx context.Context, token string) error
	// liveSessions returns an account's unexpired sessions by
	// registry.SessionHash, true for web ones; endSessionHash ends one.
	// Sign-out keeps the account's data while another device or a web
	// session is still signed in. Without them, every sign-out deletes it.
	liveSessions   func(ctx context.Context, did string) (map[string]bool, error)
	endSessionHash func(ctx context.Context, did, hash string) (bool, error)
	// devicesSince: when devices went live. Only a session older than it
	// may claim the account's device from before devices. Zero: none may.
	devicesSince time.Time
	// lookupHandle finds an account's handle from its DID (its profile), for
	// when neither the app nor the session says. Optional.
	lookupHandle func(ctx context.Context, did string) string
}

// WithHandleLookup sets how to find a handle from a DID when the app and
// the session don't say (see handleFor).
func (h *Handlers) WithHandleLookup(f func(ctx context.Context, did string) string) *Handlers {
	h.lookupHandle = f
	return h
}

// isHandle says whether s can be shown as a handle: not empty, not a DID,
// not the placeholder for one that doesn't verify.
func isHandle(s string) bool {
	return s != "" && !strings.HasPrefix(s, "did:") && s != "handle.invalid"
}

// handleFor is the handle to store for did: the one the app sent, else the
// one already stored, else its profile's. Only with none of those is it the DID, so a register that
// doesn't say (Android apps before 1.1.5) can't replace a real handle.
func (h *Handlers) handleFor(r *http.Request, did, sent string) string {
	// Handles aren't case-sensitive; store them as shown elsewhere.
	if sent = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(sent), "@")); isHandle(sent) {
		return sent
	}
	if u, err := h.reg.GetUser(r.Context(), did); err == nil && isHandle(u.Handle) {
		return u.Handle
	}
	if h.lookupHandle != nil {
		if found := h.lookupHandle(r.Context(), did); isHandle(found) {
			return found
		}
	}
	return did
}

// WithDevicesSince sets when devices went live (registry.DevicesSince).
func (h *Handlers) WithDevicesSince(t time.Time) *Handlers {
	h.devicesSince = t
	return h
}

// WithSessionList lets sign-out keep the account while it's signed in
// elsewhere, and lets a device removed from another device be signed out.
func (h *Handlers) WithSessionList(live func(ctx context.Context, did string) (map[string]bool, error), endHash func(ctx context.Context, did, hash string) (bool, error)) *Handlers {
	h.liveSessions = live
	h.endSessionHash = endHash
	return h
}

// WithSessionEnd lets Unregister (sign-out) end the caller's session, so the
// token stops working at once instead of when it goes unused.
func (h *Handlers) WithSessionEnd(f func(ctx context.Context, token string) error) *Handlers {
	h.endSession = f
	return h
}

// WithBlueskyConnected says which accounts let Courier read their Bluesky
// notifications (the only source of likes and reposts of their reposts).
func (h *Handlers) WithBlueskyConnected(f func(ctx context.Context, did string) bool) *Handlers {
	h.blueskyConnected = f
	return h
}

// WithUnifiedPush enables registration of UnifiedPush endpoints. vapidPublicKey
// is handed to clients via GET /push/config.
func (h *Handlers) WithUnifiedPush(vapidPublicKey string) *Handlers {
	h.vapidPublicKey = vapidPublicKey
	return h
}

// PushConfig tells clients which push transports the server supports.
func (h *Handlers) PushConfig(w http.ResponseWriter, r *http.Request) {
	jsonResp(w, http.StatusOK, map[string]interface{}{
		"unifiedPush":    h.vapidPublicKey != "",
		"vapidPublicKey": h.vapidPublicKey,
	})
}

// pushTarget is where a device wants its notifications delivered.
type pushTarget struct {
	DeviceToken string            `json:"deviceToken"`
	Platform    string            `json:"platform"`
	PushKeys    *push.WebPushKeys `json:"pushKeys,omitempty"` // required for "unifiedpush"
	// DeviceName is what the app calls the device, for "Your devices".
	DeviceName string `json:"deviceName,omitempty"`
	// NotificationsOn: whether the device lets Courier show notifications
	// (the stale-account sweep signs out a device that's had them off for
	// two weeks). Omitted by older apps: unknown.
	NotificationsOn *bool `json:"notificationsOn,omitempty"`
	// Checks: the app ignores check pushes quietly.
	Checks bool `json:"checks,omitempty"`
}

// validate checks the target. An empty token is allowed when allowEmptyToken
// is set: the device is signed in but has no push transport yet (for example
// a phone without Google Play services that has not set up UnifiedPush).
func (h *Handlers) validate(t *pushTarget, allowEmptyToken bool) error {
	switch t.Platform {
	case "ios", "android":
		t.PushKeys = nil
	case push.PlatformUnifiedPush:
		if t.DeviceToken == "" {
			// No endpoint yet: nothing to deliver to, so accept it even when
			// UnifiedPush is off here. Refusing would block sign-in for a
			// device that kept UnifiedPush mode across sign-out.
			t.PushKeys = nil
			break
		}
		if h.vapidPublicKey == "" {
			return fmt.Errorf("UnifiedPush is not enabled on this server")
		}
		if err := push.ValidateWebPushEndpoint(t.DeviceToken); err != nil {
			return err
		}
		if t.PushKeys == nil || t.PushKeys.P256dh == "" || t.PushKeys.Auth == "" ||
			len(t.PushKeys.P256dh) > 128 || len(t.PushKeys.Auth) > 64 {
			return fmt.Errorf("pushKeys.p256dh and pushKeys.auth are required for unifiedpush")
		}
		if err := push.ValidateWebPushKeys(t.PushKeys.P256dh, t.PushKeys.Auth); err != nil {
			return err
		}
	default:
		return fmt.Errorf("platform must be 'ios', 'android' or 'unifiedpush'")
	}
	if t.DeviceToken == "" && !allowEmptyToken {
		return fmt.Errorf("deviceToken is required")
	}
	if len(t.DeviceToken) > 4096 {
		return fmt.Errorf("deviceToken too long")
	}
	return nil
}

func (t *pushTarget) keys() (p256dh, auth string) {
	if t.PushKeys == nil {
		return "", ""
	}
	return t.PushKeys.P256dh, t.PushKeys.Auth
}

func New(reg *registry.Registry, resolveDID func(string) (string, error), onRegister, onRemove func(string)) *Handlers {
	return &Handlers{
		reg:        reg,
		resolveDID: resolveDID,
		onRegister: onRegister,
		onRemove:   onRemove,
	}
}

type RegisterRequest struct {
	Handle      string                `json:"handle"`
	DID         string                `json:"did"`
	Preferences *registry.Preferences `json:"preferences,omitempty"`
	pushTarget
}

func (h *Handlers) Register(w http.ResponseWriter, r *http.Request) {
	var req RegisterRequest
	if err := decodeBody(r, &req); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := h.validate(&req.pushTarget, true); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("register: did=%s token=%s… platform=%s", AuthedDID(r), push.TokenPrefix(req.DeviceToken), req.Platform)

	// Register only the caller's own DID — never one asserted in the body
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if req.DID != "" && req.DID != did {
		httpError(w, http.StatusForbidden, "did does not match session")
		return
	}
	handle := h.handleFor(r, did, req.Handle)

	// Without preferences in the request (the apps send none at sign-in),
	// the account keeps its own; a new account starts with the defaults.
	prefs := registry.DefaultPreferences()
	if req.Preferences != nil {
		prefs = *req.Preferences
	}

	user := &registry.User{
		DID:         did,
		Handle:      handle,
		Preferences: prefs,

		KeepPreferences: req.Preferences == nil,
	}

	if err := h.reg.Register(r.Context(), user); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to register")
		return
	}
	// This device joins the account's devices. One without a push token
	// (a simulator before it has one, push not allowed yet) is listed if
	// the app sent its ID, and leaves the other devices' pushes alone.
	if err := h.putDevice(r, did, req.pushTarget, ""); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to register device")
		return
	}

	if h.onRegister != nil {
		h.onRegister(did)
	}

	jsonResp(w, http.StatusCreated, map[string]string{"did": did, "status": "registered"})
}

// GET /preferences — the caller's saved notification types, so the apps
// show (and save back) what's stored rather than the defaults.
func (h *Handlers) GetPreferences(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	user, err := h.reg.GetUser(r.Context(), did)
	if err != nil {
		httpError(w, http.StatusNotFound, "not registered")
		return
	}
	jsonResp(w, http.StatusOK, user.Preferences)
}

// GET /preferences/bluesky — each kind of Bluesky notification's setting
// ("all", "follows" or "off"), as saved or following the notification
// types' switches until one is.
func (h *Handlers) GetBlueskyPreferences(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	user, err := h.reg.GetUser(r.Context(), did)
	if err != nil {
		httpError(w, http.StatusNotFound, "not registered")
		return
	}
	prefs, err := h.reg.BlueskyPrefs(r.Context(), did, user.Preferences)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to get preferences")
		return
	}
	// Likes and reposts of your reposts come only from Bluesky's own
	// notifications: without them those settings would do nothing, so
	// they're left out (the apps show the kinds they're given).
	if h.blueskyConnected == nil || !h.blueskyConnected(r.Context(), did) {
		delete(prefs, "likeViaRepost")
		delete(prefs, "repostViaRepost")
	}
	jsonResp(w, http.StatusOK, prefs)
}

// PUT /preferences/bluesky — saves the kinds sent, keeping the others.
func (h *Handlers) UpdateBlueskyPreferences(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var changes map[string]string
	if err := decodeBody(r, &changes); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	user, err := h.reg.GetUser(r.Context(), did)
	if err != nil {
		httpError(w, http.StatusNotFound, "not registered")
		return
	}
	if err := h.reg.SetBlueskyPrefs(r.Context(), did, changes, user.Preferences); err != nil {
		if errors.Is(err, registry.ErrBadBlueskyPref) {
			httpError(w, http.StatusBadRequest, err.Error())
		} else {
			httpError(w, http.StatusInternalServerError, "failed to save")
		}
		return
	}
	jsonResp(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (h *Handlers) UpdatePreferences(w http.ResponseWriter, r *http.Request) {
	var prefs registry.Preferences
	if err := decodeBody(r, &prefs); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}

	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}

	if err := h.reg.UpdatePreferences(r.Context(), did, prefs); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to update preferences")
		return
	}

	jsonResp(w, http.StatusOK, map[string]string{"status": "updated"})
}

// POST /device-token/release — stop pushes to a device token, without a
// session. Apps call it when signing out if DELETE /unregister failed (most
// often because the session had already expired), so a signed-out phone
// doesn't keep getting notifications. Only the device and Courier know the
// token, and releasing one can only stop that device's pushes.
func (h *Handlers) ReleaseDeviceToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceToken string `json:"deviceToken"`
		// DID, when set, releases the device for that account only: the
		// phone signed out of one of several accounts. Without it, every
		// account on the device stops pushing to it.
		DID string `json:"did,omitempty"`
	}
	if err := decodeBody(r, &req); err != nil || req.DeviceToken == "" || len(req.DeviceToken) > 2048 || len(req.DID) > 2048 {
		httpError(w, http.StatusBadRequest, "deviceToken is required")
		return
	}
	release := h.reg.RemoveByToken
	if req.DID != "" {
		release = func(ctx context.Context, token string) error { return h.reg.RemoveTokenFor(ctx, token, req.DID) }
	}
	if err := release(r.Context(), req.DeviceToken); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to release token")
		return
	}
	jsonResp(w, http.StatusOK, map[string]string{"status": "released"})
}

func (h *Handlers) GetNotifications(w http.ResponseWriter, r *http.Request) {
	did := chi.URLParam(r, "did")
	if did == "" {
		httpError(w, http.StatusBadRequest, "did is required")
		return
	}
	if did != AuthedDID(r) {
		httpError(w, http.StatusForbidden, "forbidden")
		return
	}

	notifs, err := h.reg.GetNotifications(r.Context(), did)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to fetch notifications")
		return
	}

	jsonResp(w, http.StatusOK, notifs)
}

func (h *Handlers) ClearNotifications(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if err := h.reg.ClearNotifications(r.Context(), did); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to clear notifications")
		return
	}
	jsonResp(w, http.StatusOK, map[string]string{"status": "cleared"})
}

func (h *Handlers) DeleteNotification(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var req struct {
		URI string `json:"uri"`
	}
	if err := decodeBody(r, &req); err != nil || req.URI == "" {
		httpError(w, http.StatusBadRequest, "uri is required")
		return
	}
	if err := h.reg.DeleteNotification(r.Context(), did, req.URI); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to delete notification")
		return
	}
	jsonResp(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// ResolveDID resolves a Bluesky handle to a DID via the public API.
func ResolveDID(bskyAPIURL string) func(string) (string, error) {
	return func(handle string) (string, error) {
		handle = strings.TrimPrefix(handle, "@")
		url := fmt.Sprintf("%s/xrpc/com.atproto.identity.resolveHandle?handle=%s", bskyAPIURL, handle)
		resp, err := http.Get(url)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			return "", fmt.Errorf("resolve failed: %s", string(body))
		}
		var result struct {
			DID string `json:"did"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return "", err
		}
		return result.DID, nil
	}
}

func decodeBody(r *http.Request, v interface{}) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func httpError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func jsonResp(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// isAPNsToken reports whether token looks like an APNs device token: hex,
// an even number of digits (32 bytes today; Apple says the length may
// change). FCM tokens carry ':' and base64url letters, so never match.
func isAPNsToken(token string) bool {
	if len(token) < 32 || len(token) > 200 || len(token)%2 != 0 {
		return false
	}
	for _, c := range token {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return false
		}
	}
	return true
}
