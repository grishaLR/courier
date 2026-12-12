package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/grishalr/courier-social/internal/bskynotif"
	"github.com/grishalr/courier-social/internal/inbound"
	"github.com/grishalr/courier-social/internal/oauth"
	"github.com/grishalr/courier-social/internal/registry"
	"github.com/grishalr/courier-social/internal/tanglednotif"
)

// Connecting an app that pushes to Courier (see internal/inbound):
//
//  1. POST /connect/{app}/start — a second, opt-in sign-in that asks only for
//     the app's push permission set.
//  2. The OAuth callback (shared with sign-in) calls completeConnect: it
//     registers a fresh Web Push subscription with the app through the
//     user's PDS, then revokes the tokens. Courier keeps no credentials.
//  3. DELETE /connect/{app} deletes Courier's side; the app's next push gets
//     410 Gone and the app drops the subscription.

// ConnectScope is the OAuth scope that lets Courier register for an app's
// pushes. The service reference's "#" is percent-encoded in scope strings.
func ConnectScope(pc *registry.PushConnector) string {
	return "include:" + pc.PermissionSet + "?aud=" + strings.ReplaceAll(pc.Service, "#", "%23")
}

// ClientScopes is every scope Courier's OAuth client may request.
func ClientScopes() string {
	scopes := []string{"atproto", bskynotif.Scope, tanglednotif.Scope}
	for _, app := range registry.CatalogAll() {
		if app.PushConnector != nil {
			scopes = append(scopes, ConnectScope(app.PushConnector))
		}
	}
	return strings.Join(scopes, " ")
}

type ConnectHandlers struct {
	oauth   *OAuthHandlers
	store   *inbound.Store
	inbound *inbound.Handler
	// enableApp turns on notifications from an app the user just connected.
	enableApp func(ctx context.Context, did, app string) error
}

// WithAppEnabler sets how a successful connect turns on the app's
// notifications. Clients store apps they haven't seen as off, so without this
// a connected app could stay silent.
func (c *ConnectHandlers) WithAppEnabler(f func(ctx context.Context, did, app string) error) *ConnectHandlers {
	c.enableApp = f
	return c
}

func NewConnectHandlers(oh *OAuthHandlers, store *inbound.Store, ih *inbound.Handler) *ConnectHandlers {
	c := &ConnectHandlers{oauth: oh, store: store, inbound: ih}
	oh.connect = c
	return c
}

type connectableApp struct {
	App        string `json:"app"`
	AppName    string `json:"appName"`
	AppURL     string `json:"appUrl"`
	FaviconURL string `json:"faviconUrl,omitempty"`
	Connected  bool   `json:"connected"`
}

// GET /connect — apps the user can connect, and which are connected.
func (c *ConnectHandlers) List(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	subs, err := c.store.ForUser(r.Context(), did)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "failed to load connections")
		return
	}
	out := []connectableApp{}
	for _, app := range registry.CatalogAll() {
		if app.PushConnector == nil {
			continue
		}
		_, connected := subs[app.CollectionPrefix]
		out = append(out, connectableApp{
			App: app.CollectionPrefix, AppName: app.AppName, AppURL: app.AppURL,
			FaviconURL: app.FaviconURL, Connected: connected,
		})
	}
	jsonResp(w, http.StatusOK, out)
}

// POST /connect/{app}/start — returns the URL of the permission prompt.
func (c *ConnectHandlers) Start(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	app, ok := registry.CatalogPushConnector(chi.URLParam(r, "app"))
	if !ok {
		httpError(w, http.StatusNotFound, "unknown app")
		return
	}
	var req struct {
		Mobile bool `json:"mobile"`
	}
	if r.ContentLength > 0 {
		if err := decodeBody(r, &req); err != nil {
			httpError(w, http.StatusBadRequest, "invalid body")
			return
		}
	}

	pdsURL, err := oauth.ResolvePDS(did)
	if err != nil {
		httpError(w, http.StatusBadGateway, "could not resolve your PDS")
		return
	}
	authServer, err := oauth.FetchAuthServerMetadata(pdsURL)
	if err != nil {
		httpError(w, http.StatusBadGateway, "could not fetch auth server metadata")
		return
	}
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

	scope := "atproto " + ConnectScope(app.PushConnector)
	requestURI, state, err := oauth.PushAuthorizationRequest(authServer, c.oauth.clientMetadataURL, c.oauth.redirectURI, challenge, did, scope, dpopKey)
	if err != nil {
		log.Printf("connect: PAR failed for %s: %v", app.CollectionPrefix, err)
		httpError(w, http.StatusBadGateway, "authorization request failed")
		return
	}
	if err := c.oauth.sessions.SaveOAuthState(r.Context(), state, &oauth.OAuthState{
		CodeVerifier:  verifier,
		DPoP:          oauth.DPoPKeyToState(dpopKey),
		DID:           did,
		AuthServer:    *authServer,
		Mobile:        req.Mobile,
		RedirectURI:   c.oauth.redirectURI,
		ClientMetaURL: c.oauth.clientMetadataURL,
		ConnectApp:    app.CollectionPrefix,
		PDS:           pdsURL,
	}); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to save state")
		return
	}
	jsonResp(w, http.StatusOK, map[string]string{
		"authorizationURL": oauth.BuildAuthorizationURL(authServer, c.oauth.clientMetadataURL, requestURI),
	})
}

// DELETE /connect/{app}
func (c *ConnectHandlers) Disconnect(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	app := chi.URLParam(r, "app")
	if err := c.store.Delete(r.Context(), did, app); err != nil {
		httpError(w, http.StatusInternalServerError, "failed to disconnect")
		return
	}
	jsonResp(w, http.StatusOK, map[string]string{"status": "disconnected"})
}

// completeConnect runs from the OAuth callback for a connect flow and
// redirects to the result.
func (c *ConnectHandlers) completeConnect(w http.ResponseWriter, r *http.Request, st *oauth.OAuthState, code string) {
	appPrefix := st.ConnectApp
	err := c.connect(r.Context(), st, code)
	if err != nil {
		log.Printf("connect: %s for %s failed: %v", appPrefix, st.DID, err)
	} else {
		log.Printf("connect: %s connected for %s", appPrefix, st.DID)
		if c.enableApp != nil {
			if eerr := c.enableApp(r.Context(), st.DID, appPrefix); eerr != nil {
				log.Printf("connect: enable %s for %s: %v", appPrefix, st.DID, eerr)
			}
		}
	}
	c.redirectResult(w, r, st, err)
}

// failConnect redirects a connect flow that ended at the authorization server
// (the user denied the permission, or the server reported an error).
func (c *ConnectHandlers) failConnect(w http.ResponseWriter, r *http.Request, st *oauth.OAuthState, oauthErr string) {
	log.Printf("connect: %s for %s: authorization server returned %s", st.ConnectApp, st.DID, oauthErr)
	msg := "Something went wrong. Try again."
	if oauthErr == "access_denied" {
		name := st.ConnectApp
		if app, ok := registry.CatalogPushConnector(st.ConnectApp); ok {
			name = app.AppName
		}
		msg = "Permission to receive " + name + " notifications wasn't granted."
	}
	c.redirectResult(w, r, st, &connectError{msg, oauthErr})
}

func (c *ConnectHandlers) redirectResult(w http.ResponseWriter, r *http.Request, st *oauth.OAuthState, err error) {
	appPrefix := st.ConnectApp
	q := url.Values{"app": {appPrefix}}
	if err != nil {
		q.Set("status", "error")
		q.Set("message", userMessage(err))
	} else {
		q.Set("status", "connected")
	}
	if st.Mobile {
		http.Redirect(w, r, "social.courier:/connect/callback?"+q.Encode(), http.StatusFound)
		return
	}
	http.Redirect(w, r, "https://courier.social/connect#"+q.Encode(), http.StatusFound)
}

type connectError struct{ user, detail string }

func (e *connectError) Error() string { return e.user + ": " + e.detail }

func userMessage(err error) string {
	if ce, ok := err.(*connectError); ok {
		return ce.user
	}
	return "Something went wrong. Try again."
}

func (c *ConnectHandlers) connect(ctx context.Context, st *oauth.OAuthState, code string) error {
	app, ok := registry.CatalogPushConnector(st.ConnectApp)
	if !ok {
		return &connectError{"That app can't be connected.", "unknown app " + st.ConnectApp}
	}
	pc := app.PushConnector
	dpopKey, err := oauth.DPoPKeyFromState(st.DPoP)
	if err != nil {
		return err
	}
	token, err := oauth.ExchangeCodeForToken(&st.AuthServer, code, st.CodeVerifier, st.ClientMetaURL, st.RedirectURI, dpopKey)
	if err != nil {
		return &connectError{"Sign-in failed. Try again.", err.Error()}
	}
	// Courier keeps no credentials: revoke whatever happens next.
	defer func() {
		rctx := context.WithoutCancel(ctx)
		for _, t := range []string{token.RefreshToken, token.AccessToken} {
			if err := oauth.RevokeToken(rctx, &st.AuthServer, st.ClientMetaURL, t, dpopKey); err != nil {
				log.Printf("connect: revoke: %v", err)
			}
		}
	}()
	if err := verifySubject(token, st); err != nil {
		return &connectError{"You signed in as a different account.", err.Error()}
	}
	sub, recv, err := c.store.Create(ctx, st.DID, app.CollectionPrefix)
	if err != nil {
		return err
	}
	platform := pc.Platform
	if platform == "" {
		platform = "web"
	}
	body, _ := json.Marshal(map[string]string{
		"provider": "webpush",
		"platform": platform,
		"endpoint": c.inbound.Endpoint(sub),
		"p256dh":   recv.P256dh(),
		"auth":     recv.Auth(),
	})
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("atproto-proxy", pc.Service)
	status, resp, err := oauth.DPoPRequest(ctx, dpopKey, token.AccessToken, "POST",
		strings.TrimRight(st.PDS, "/")+"/xrpc/"+pc.Register, header, body)
	if err != nil || status/100 != 2 {
		// Remove only this attempt's subscription: a concurrent connect may
		// have succeeded and replaced it.
		c.store.DeleteSubscription(context.WithoutCancel(ctx), st.DID, app.CollectionPrefix, sub.ID)
		if err == nil {
			err = fmt.Errorf("%s returned %d: %.300s", pc.Register, status, resp)
		}
		// The PDS enforces the granted scope: 401/403 means the permission
		// wasn't granted (or the server doesn't support it).
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return &connectError{"Permission to receive " + app.AppName + " notifications wasn't granted.", err.Error()}
		}
		return &connectError{app.AppName + " didn't accept the connection. Try again later.", err.Error()}
	}
	return nil
}
