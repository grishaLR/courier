package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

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
	// endSession deletes a session; Unregister ends the one it was called with.
	endSession func(ctx context.Context, token string) error
}

// WithSessionEnd lets Unregister (sign-out) end the caller's session, so the
// token stops working at once instead of when it goes unused.
func (h *Handlers) WithSessionEnd(f func(ctx context.Context, token string) error) *Handlers {
	h.endSession = f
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
	handle := req.Handle
	if handle == "" {
		handle = did // we'll hydrate the handle later
	}

	// Without preferences in the request (the apps send none at sign-in),
	// the account keeps its own; a new account starts with the defaults.
	prefs := registry.DefaultPreferences()
	if req.Preferences != nil {
		prefs = *req.Preferences
	}

	p256dh, auth := req.keys()
	user := &registry.User{
		DID:         did,
		Handle:      handle,
		DeviceToken: req.DeviceToken,
		Platform:    req.Platform,
		PushP256dh:  p256dh,
		PushAuth:    auth,
		Preferences: prefs,

		KeepPreferences: req.Preferences == nil,
	}

	if err := h.reg.Register(r.Context(), user); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to register")
		return
	}

	if h.onRegister != nil {
		h.onRegister(did)
	}

	jsonResp(w, http.StatusCreated, map[string]string{"did": did, "status": "registered"})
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
	var err error
	if req.Platform == "" && isAPNsToken(req.DeviceToken) {
		// iOS clients up to 1.0.7 send only the token. Keeping the
		// account's stored platform sent an iPhone's APNs token to FCM
		// whenever the account had last registered from Android: FCM
		// rejects it, the token is cleared, and that iPhone gets no pushes
		// while its inbox fills. An APNs token is plain hex, which an FCM
		// token never is, so it says which platform it's for.
		req.Platform = "ios"
	}
	if req.Platform == "" {
		// Older clients send only a rotated token for their existing platform.
		if req.DeviceToken == "" {
			httpError(w, http.StatusBadRequest, "deviceToken is required")
			return
		}
		// The token is an APNs or FCM token. Storing it under a UnifiedPush
		// target would make the next send reject it as a bad endpoint and
		// clear it, so refuse; the client must name its platform.
		if u, gerr := h.reg.GetUser(r.Context(), did); gerr == nil && u != nil && u.Platform == push.PlatformUnifiedPush {
			httpError(w, http.StatusConflict, "this account delivers through UnifiedPush; send platform with the token")
			return
		}
		err = h.reg.UpdateDeviceToken(r.Context(), did, req.DeviceToken)
	} else {
		// Switching transport (FCM ↔ UnifiedPush) or a new UnifiedPush endpoint.
		// An empty token means "this device has no push transport right now".
		if verr := h.validate(&req, true); verr != nil {
			httpError(w, http.StatusBadRequest, verr.Error())
			return
		}
		p256dh, auth := req.keys()
		err = h.reg.UpdatePushTarget(r.Context(), did, req.DeviceToken, req.Platform, p256dh, auth)
	}
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to update token")
		return
	}
	log.Printf("token refresh: %s → %s… (%s)", did, push.TokenPrefix(req.DeviceToken), req.Platform)
	jsonResp(w, http.StatusOK, map[string]string{"status": "updated"})
}

func (h *Handlers) Unregister(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}

	if err := h.reg.Unregister(r.Context(), did); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to unregister")
		return
	}

	if h.onRemove != nil {
		h.onRemove(did)
	}
	if h.endSession != nil {
		if token := authedToken(r); token != "" {
			if err := h.endSession(r.Context(), token); err != nil {
				log.Printf("unregister: end session for %s: %v", did, err)
			}
		}
	}

	jsonResp(w, http.StatusOK, map[string]string{"status": "unregistered"})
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
