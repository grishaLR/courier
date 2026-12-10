package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/grishalr/courier-social/internal/oauth"
)

type OAuthHandlers struct {
	sessions          *oauth.SessionStore
	clientMetadataURL string
	redirectURI       string
	baseURL           string
	connect           *ConnectHandlers // set by NewConnectHandlers
	// signInScope is asked for at sign-in besides "atproto", and onSignIn
	// receives the tokens (see WithSignInGrant).
	signInScope string
	onSignIn    func(ctx context.Context, st *oauth.OAuthState, tok *oauth.TokenResponse) error
}

// WithSignInGrant asks for scope at sign-in and hands the token response to
// save, which may keep it (Courier reads Bluesky notifications with it).
// A server that refuses the scope still gets a plain sign-in.
func (h *OAuthHandlers) WithSignInGrant(scope string, save func(ctx context.Context, st *oauth.OAuthState, tok *oauth.TokenResponse) error) *OAuthHandlers {
	h.signInScope, h.onSignIn = scope, save
	return h
}

// keepGrant passes a sign-in's tokens to onSignIn. Failing to keep them
// doesn't fail the sign-in: notifications then come from the firehose.
func (h *OAuthHandlers) keepGrant(ctx context.Context, st *oauth.OAuthState, tok *oauth.TokenResponse) {
	if h.onSignIn == nil {
		return
	}
	if err := h.onSignIn(ctx, st, tok); err != nil {
		log.Printf("oauth: keep grant for %s: %v", tok.Sub, err)
	}
}

func NewOAuthHandlers(sessions *oauth.SessionStore, baseURL string) *OAuthHandlers {
	var clientMetadataURL, redirectURI string
	if strings.HasPrefix(baseURL, "http://localhost") {
		// ATProto's development client: the client ID is exactly
		// "http://localhost" (no port), naming its redirect and scope in the
		// query; the redirect itself goes to 127.0.0.1 (RFC 8252), port
		// and all. A client ID on 127.0.0.1:8080 is refused as
		// invalid_client_metadata.
		loopback := strings.Replace(baseURL, "localhost", "127.0.0.1", 1)
		redirectURI = loopback + "/auth/callback"
		clientMetadataURL = "http://localhost?" + url.Values{
			"redirect_uri": {redirectURI}, "scope": {"atproto"},
		}.Encode()
	} else {
		clientMetadataURL = "https://courier.social/oauth-client-metadata.json"
		redirectURI = "https://api.courier.social/auth/callback"
	}
	return &OAuthHandlers{
		sessions:          sessions,
		clientMetadataURL: clientMetadataURL,
		redirectURI:       redirectURI,
		baseURL:           baseURL,
	}
}

// GET /oauth-client-metadata.json — the metadata this server's client
// needs. Production's client ID is the static copy on courier.social
// (web/public/oauth-client-metadata.json), which must match.
func (h *OAuthHandlers) ClientMetadata(w http.ResponseWriter, r *http.Request) {
	meta := map[string]interface{}{
		"client_id":                h.clientMetadataURL,
		"client_name":              "Courier",
		"client_uri":               h.baseURL,
		"redirect_uris":            []string{h.redirectURI},
		"scope":                    ClientScopes(),
		"grant_types":              []string{"authorization_code", "refresh_token"},
		"response_types":           []string{"code"},
		"dpop_bound_access_tokens": true,
	}
	if oauth.Confidential() {
		meta["application_type"] = "web"
		meta["token_endpoint_auth_method"] = "private_key_jwt"
		meta["token_endpoint_auth_signing_alg"] = "ES256"
		meta["jwks_uri"] = PublicJWKSURL
	} else {
		meta["application_type"] = "native"
		meta["token_endpoint_auth_method"] = "none"
	}
	jsonResp(w, http.StatusOK, meta)
}

// PublicJWKSURL is where the production client's public keys are published.
const PublicJWKSURL = "https://api.courier.social/oauth/jwks.json"

// GET /oauth/jwks.json — the client's public signing keys.
func (h *OAuthHandlers) JWKS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	jsonResp(w, http.StatusOK, oauth.ClientJWKS())
}

// POST /auth/oauth/start — starts the OAuth flow
func (h *OAuthHandlers) Start(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Handle   string `json:"handle"`
		Mobile   bool   `json:"mobile,omitempty"`
		Platform string `json:"platform,omitempty"` // "ios" | "android"
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Handle == "" {
		httpError(w, http.StatusBadRequest, "handle is required")
		return
	}

	// Resolve handle → DID → PDS
	did, err := oauth.ResolveHandle(req.Handle)
	if err != nil {
		httpError(w, http.StatusBadRequest, "could not resolve handle: "+err.Error())
		return
	}

	pdsURL, err := oauth.ResolvePDS(did)
	if err != nil {
		httpError(w, http.StatusBadRequest, "could not resolve PDS: "+err.Error())
		return
	}

	authServer, err := oauth.FetchAuthServerMetadata(pdsURL)
	if err != nil {
		httpError(w, http.StatusBadGateway, "could not fetch auth server metadata")
		return
	}

	// Generate PKCE + DPoP
	verifier, challenge, err := oauth.GeneratePKCE()
	if err != nil {
		httpError(w, http.StatusInternalServerError, "pkce generation failed")
		return
	}
	dpopKey, err := oauth.GenerateDPoPKey()
	if err != nil {
		httpError(w, http.StatusInternalServerError, "key generation failed")
		return
	}

	clientMetaURL := h.clientMetadataURL
	redirectURI := h.redirectURI

	// PAR request
	scope := "atproto"
	if h.signInScope != "" && !strings.HasPrefix(clientMetaURL, "http://") {
		scope += " " + h.signInScope
	}
	requestURI, state, err := oauth.PushAuthorizationRequest(authServer, clientMetaURL, redirectURI, challenge, req.Handle, scope, dpopKey)
	if err != nil && scope != "atproto" {
		// A PDS that doesn't know the permission (an older or other
		// implementation) can still sign the user in.
		log.Printf("oauth: PAR with %q failed, retrying without it: %v", h.signInScope, err)
		requestURI, state, err = oauth.PushAuthorizationRequest(authServer, clientMetaURL, redirectURI, challenge, req.Handle, "atproto", dpopKey)
	}
	if err != nil {
		log.Printf("oauth: PAR failed: %v", err)
		httpError(w, http.StatusBadGateway, "authorization request failed: "+err.Error())
		return
	}

	// Store state in Redis keyed by the state UUID (matches callback)
	oauthState := &oauth.OAuthState{
		CodeVerifier:  verifier,
		DPoP:          oauth.DPoPKeyToState(dpopKey),
		DID:           did,
		AuthServer:    *authServer,
		Mobile:        req.Mobile,
		RedirectURI:   redirectURI,
		ClientMetaURL: clientMetaURL,
		PDS:           pdsURL,
	}
	if err := h.sessions.SaveOAuthState(r.Context(), state, oauthState); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to save state")
		return
	}

	authURL := oauth.BuildAuthorizationURL(authServer, clientMetaURL, requestURI)

	jsonResp(w, http.StatusOK, map[string]string{
		"authorizationURL": authURL,
		"state":            state,
	})
}

// GET /auth/callback — handles the OAuth redirect
func (h *OAuthHandlers) Callback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	// The authorization server reports a denial or failure with ?error= and no
	// code. For a connect flow, send the user back to the app with the result
	// rather than leaving them on an error page in the browser.
	if oauthErr := r.URL.Query().Get("error"); oauthErr != "" && code == "" && state != "" && h.connect != nil {
		if st, err := h.sessions.GetOAuthState(r.Context(), state); err == nil && st.ConnectApp != "" {
			h.connect.failConnect(w, r, st, oauthErr)
			return
		}
	}
	if code == "" || state == "" {
		httpError(w, http.StatusBadRequest, "missing code or state")
		return
	}

	oauthState, err := h.sessions.GetOAuthState(r.Context(), state)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid or expired state")
		return
	}

	// The same redirect URI serves "connect an app" flows.
	if oauthState.ConnectApp != "" {
		if h.connect == nil {
			httpError(w, http.StatusNotFound, "connecting apps is not enabled")
			return
		}
		h.connect.completeConnect(w, r, oauthState, code)
		return
	}

	dpopKey, err := oauth.DPoPKeyFromState(oauthState.DPoP)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to restore key")
		return
	}

	token, err := oauth.ExchangeCodeForToken(&oauthState.AuthServer, code, oauthState.CodeVerifier, h.clientMetadataURL, h.redirectURI, dpopKey)
	if err != nil {
		log.Printf("oauth: token exchange failed: %v", err)
		httpError(w, http.StatusBadGateway, "token exchange failed")
		return
	}

	if err := verifySubject(token, oauthState); err != nil {
		log.Printf("oauth: callback rejected: %v", err)
		httpError(w, http.StatusForbidden, err.Error())
		return
	}
	h.keepGrant(r.Context(), oauthState, token)

	// Create session: a web sign-in unless the app started the flow.
	sessionToken, err := h.sessions.CreateSessionFor(r.Context(), token.Sub, "", !oauthState.Mobile)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to create session")
		return
	}

	// Check if this is a mobile OAuth flow (state stored with mobile flag)
	if oauthState.Mobile {
		// Redirect to the iOS app via custom URL scheme
		redirectURL := fmt.Sprintf("social.courier:/auth/callback?session=%s&did=%s",
			url.QueryEscape(sessionToken), url.QueryEscape(token.Sub))
		http.Redirect(w, r, redirectURL, http.StatusFound)
		return
	}

	// Web flow — redirect to web app
	redirectURL := fmt.Sprintf("https://courier.social/api#demo&session=%s", url.QueryEscape(sessionToken))
	http.Redirect(w, r, redirectURL, http.StatusFound)
}

// POST /auth/oauth/exchange — mobile: app received code+state via custom scheme,
// server completes the token exchange and returns a session token.
func (h *OAuthHandlers) Exchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Code == "" || req.State == "" {
		httpError(w, http.StatusBadRequest, "code and state are required")
		return
	}

	oauthState, err := h.sessions.GetOAuthState(r.Context(), req.State)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid or expired state")
		return
	}
	if oauthState.ConnectApp != "" {
		// Connect flows complete in the server callback, never here: this
		// endpoint would hand out a sign-in session instead.
		httpError(w, http.StatusBadRequest, "invalid or expired state")
		return
	}

	dpopKey, err := oauth.DPoPKeyFromState(oauthState.DPoP)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to restore key")
		return
	}

	clientMetaURL := oauthState.ClientMetaURL
	redirectURI := oauthState.RedirectURI
	if clientMetaURL == "" {
		clientMetaURL = "https://courier.social/oauth-client-metadata.json"
	}
	if redirectURI == "" {
		redirectURI = "social.courier:/auth/callback"
	}

	token, err := oauth.ExchangeCodeForToken(&oauthState.AuthServer, req.Code, oauthState.CodeVerifier, clientMetaURL, redirectURI, dpopKey)
	if err != nil {
		log.Printf("oauth: exchange failed: %v", err)
		httpError(w, http.StatusBadGateway, "token exchange failed")
		return
	}
	if err := verifySubject(token, oauthState); err != nil {
		log.Printf("oauth: exchange rejected: %v", err)
		httpError(w, http.StatusForbidden, err.Error())
		return
	}
	if oauthState.ClientMetaURL == clientMetaURL {
		h.keepGrant(r.Context(), oauthState, token)
	}

	sessionToken, err := h.sessions.CreateSession(r.Context(), token.Sub, "")
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to create session")
		return
	}

	jsonResp(w, http.StatusOK, map[string]string{
		"sessionToken": sessionToken,
		"did":          token.Sub,
	})
}

// verifySubject checks that the token is for the account the flow started
// with. Start resolved that account's DID to its PDS and used the PDS's
// authorization server, so only a matching sub proves the authoritative
// server vouched for it. Without this, a malicious authorization server could
// name any DID as sub and get a Courier session for it (ATProto OAuth spec:
// clients must verify sub).
func verifySubject(token *oauth.TokenResponse, state *oauth.OAuthState) error {
	if token.Sub == "" {
		return fmt.Errorf("no DID in token response")
	}
	if state.DID == "" || token.Sub != state.DID {
		return fmt.Errorf("signed in as a different account than requested")
	}
	return nil
}

// GET /auth/session — check current session
func (h *OAuthHandlers) GetSession(w http.ResponseWriter, r *http.Request) {
	token := ""
	// Check Bearer token first, then cookie
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		token = strings.TrimPrefix(auth, "Bearer ")
	} else if cookie, err := r.Cookie("session"); err == nil {
		token = cookie.Value
	}
	if token == "" {
		httpError(w, http.StatusUnauthorized, "not logged in")
		return
	}

	session, err := h.sessions.GetSession(r.Context(), token)
	if err != nil {
		httpError(w, http.StatusUnauthorized, "invalid session")
		return
	}

	jsonResp(w, http.StatusOK, session)
}

// POST /auth/logout — destroy session
func (h *OAuthHandlers) Logout(w http.ResponseWriter, r *http.Request) {
	// Delete Bearer token session if present
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		bearerToken := strings.TrimPrefix(auth, "Bearer ")
		h.sessions.DeleteSession(r.Context(), bearerToken)
	}

	// Delete cookie session if present
	cookie, err := r.Cookie("session")
	if err == nil {
		h.sessions.DeleteSession(r.Context(), cookie.Value)
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})

	jsonResp(w, http.StatusOK, map[string]string{"status": "logged out"})
}
