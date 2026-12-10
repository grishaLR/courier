package handlers

import (
	"context"
	"net/http"
	"strings"

	"github.com/grishalr/courier-social/internal/oauth"
)

type contextKey string

const (
	authedDIDKey   contextKey = "authedDID"
	authedTokenKey contextKey = "authedToken"
	// sessionAtKey: when the request's session was made (zero if unknown).
	sessionAtKey contextKey = "sessionAt"
)

// RequireAuth middleware verifies the caller has a valid session.
// Accepts either:
//   - Authorization: Bearer <session-token> (from OAuth flow)
//   - session cookie (web)
//
// On success, sets the authenticated DID in the request context.
func RequireAuth(sessions *oauth.SessionStore) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Try Bearer token first (OAuth sessions)
			if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
				token := strings.TrimPrefix(auth, "Bearer ")
				session, err := sessions.GetSession(r.Context(), token)
				if err == nil && session.DID != "" {
					ctx := context.WithValue(r.Context(), authedDIDKey, session.DID)
					ctx = context.WithValue(ctx, authedTokenKey, token)
					ctx = context.WithValue(ctx, sessionAtKey, session.CreatedAt)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}

			// Try session cookie
			if cookie, err := r.Cookie("session"); err == nil {
				session, err := sessions.GetSession(r.Context(), cookie.Value)
				if err == nil && session.DID != "" {
					ctx := context.WithValue(r.Context(), authedDIDKey, session.DID)
					ctx = context.WithValue(ctx, authedTokenKey, cookie.Value)
					ctx = context.WithValue(ctx, sessionAtKey, session.CreatedAt)
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}

			httpError(w, http.StatusUnauthorized, "authentication required")
		})
	}
}

// WithAuthedDID returns ctx carrying did as the signed-in user, as
// RequireAuth sets it (for handlers outside this package and their tests).
func WithAuthedDID(ctx context.Context, did string) context.Context {
	return context.WithValue(ctx, authedDIDKey, did)
}

// AuthedDID returns the authenticated DID from the request context.
func AuthedDID(r *http.Request) string {
	did, _ := r.Context().Value(authedDIDKey).(string)
	return did
}

// authedToken returns the session token that authenticated the request.
func authedToken(r *http.Request) string {
	t, _ := r.Context().Value(authedTokenKey).(string)
	return t
}
