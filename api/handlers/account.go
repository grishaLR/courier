package handlers

import (
	"log"
	"net/http"

	"github.com/grishalr/courier-social/internal/registry"
)

// DELETE /account: delete everything Courier keeps for the account, from
// every phone and browser at once: its inbox, settings, apps, devices and
// sign-ins. Unlike signing out, it doesn't wait for the last device. The
// person's ATProto account and records are their own and aren't touched.
// (The App Store and Google Play ask for this in the app.)
func (h *Handlers) DeleteAccount(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	ctx := r.Context()
	token := authedToken(r)

	// Every other sign-in first, while the list of them still exists
	// (Unregister deletes it). This one ends last, so a failed request can
	// be retried.
	if h.liveSessions != nil && h.endSessionHash != nil {
		live, err := h.liveSessions(ctx, did)
		if err != nil {
			httpError(w, http.StatusInternalServerError, "failed to delete")
			return
		}
		mine := registry.SessionHash(token)
		for hash := range live {
			if hash == mine {
				continue
			}
			if _, err := h.endSessionHash(ctx, did, hash); err != nil {
				httpError(w, http.StatusInternalServerError, "failed to delete")
				return
			}
		}
	}
	if err := h.reg.Unregister(ctx, did); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to delete")
		return
	}
	if h.onRemove != nil {
		h.onRemove(did)
	}
	if h.endSession != nil && token != "" {
		if err := h.endSession(ctx, token); err != nil {
			log.Printf("delete account: end session for %s: %v", did, err)
		}
	}
	log.Printf("account deleted: %s", did)
	jsonResp(w, http.StatusOK, map[string]string{"status": "deleted"})
}
