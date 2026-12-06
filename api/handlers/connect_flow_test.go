package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/grishalr/courier-social/internal/inbound"
	"github.com/grishalr/courier-social/internal/oauth"
	"github.com/grishalr/courier-social/internal/registry"
)

type fakeAtproto struct {
	t            *testing.T
	srv          *httptest.Server
	sub          string // DID the auth server puts in the token
	registerCode int
	mu           sync.Mutex
	registered   map[string]string
	revoked      []string
	sawNonce     bool
}

func newFakeAtproto(t *testing.T) *fakeAtproto {
	f := &fakeAtproto{t: t, sub: "did:plc:alice", registerCode: 200}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"access_token": "AT-123", "refresh_token": "RT-456", "token_type": "DPoP",
			"sub": f.sub, "scope": "atproto include:social.colibri.beta.permissionPush?aud=did:web:api.colibri.social%23colibri_notifs",
		})
	})
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		f.revoked = append(f.revoked, r.Form.Get("token"))
		f.mu.Unlock()
	})
	mux.HandleFunc("POST /xrpc/social.colibri.beta.notification.registerPush", func(w http.ResponseWriter, r *http.Request) {
		// Behave like a PDS: demand a DPoP nonce first.
		proof := r.Header.Get("DPoP")
		claims := decodeJWTPayload(t, proof)
		if claims["nonce"] == nil {
			w.Header().Set("DPoP-Nonce", "n-1")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.sawNonce = true
		ath := sha256.Sum256([]byte("AT-123"))
		if r.Header.Get("Authorization") != "DPoP AT-123" ||
			claims["ath"] != base64.RawURLEncoding.EncodeToString(ath[:]) ||
			claims["htu"] != f.srv.URL+"/xrpc/social.colibri.beta.notification.registerPush" ||
			r.Header.Get("atproto-proxy") != "did:web:api.colibri.social#colibri_notifs" {
			t.Errorf("bad resource request: auth=%q proxy=%q claims=%v", r.Header.Get("Authorization"), r.Header.Get("atproto-proxy"), claims)
		}
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		json.Unmarshal(body, &f.registered)
		f.mu.Unlock()
		w.WriteHeader(f.registerCode)
		w.Write([]byte(`{}`))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	// The fake servers are on loopback over http, which production refuses.
	prevClient, prevHTTPS := oauth.HTTPClient, oauth.RequireHTTPS
	oauth.HTTPClient, oauth.RequireHTTPS = f.srv.Client(), false
	t.Cleanup(func() { oauth.HTTPClient, oauth.RequireHTTPS = prevClient, prevHTTPS })
	return f
}

func decodeJWTPayload(t *testing.T, jwt string) map[string]any {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", jwt)
	}
	b, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

func connectFixture(t *testing.T) (*ConnectHandlers, *inbound.Store, *fakeAtproto, *oauth.OAuthState) {
	t.Helper()
	apps, err := registry.LoadCatalogFromFile("../../web/public/app_catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	registry.SetCatalog(apps)
	t.Cleanup(func() { registry.SetCatalog(nil) })

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	store := inbound.NewStore(rdb)
	ih := inbound.NewHandler(store, "https://api.courier.social", func(context.Context, *inbound.Notification) {})
	oh := NewOAuthHandlers(oauth.NewSessionStore(rdb), "https://courier.social")
	c := NewConnectHandlers(oh, store, ih)

	fake := newFakeAtproto(t)
	key, _ := oauth.GenerateDPoPKey()
	st := &oauth.OAuthState{
		CodeVerifier: "v", DPoP: oauth.DPoPKeyToState(key), DID: "did:plc:alice",
		AuthServer: oauth.AuthServerMetadata{
			TokenEndpoint:      fake.srv.URL + "/token",
			RevocationEndpoint: fake.srv.URL + "/revoke",
		},
		Mobile: true, RedirectURI: oh.redirectURI, ClientMetaURL: oh.clientMetadataURL,
		ConnectApp: "social.colibri", PDS: fake.srv.URL,
	}
	return c, store, fake, st
}

func TestConnectRegistersAndRevokes(t *testing.T) {
	c, store, fake, st := connectFixture(t)

	w := httptest.NewRecorder()
	c.completeConnect(w, httptest.NewRequest("GET", "/auth/callback", nil), st, "code-1")
	if loc := w.Header().Get("Location"); loc != "social.courier:/connect/callback?app=social.colibri&status=connected" {
		t.Fatalf("redirect = %q", loc)
	}
	if !fake.sawNonce {
		t.Error("PDS nonce retry not exercised")
	}
	subs, _ := store.ForUser(context.Background(), "did:plc:alice")
	id := subs["social.colibri"]
	if id == "" {
		t.Fatal("no subscription stored")
	}
	reg := fake.registered
	if reg["provider"] != "webpush" || reg["platform"] != "web" ||
		reg["endpoint"] != "https://api.courier.social/inbound/webpush/"+id ||
		reg["p256dh"] == "" || reg["auth"] == "" {
		t.Fatalf("registerPush input = %v", reg)
	}
	if strings.Join(fake.revoked, ",") != "RT-456,AT-123" {
		t.Fatalf("revoked = %v, want both tokens", fake.revoked)
	}
}

func TestConnectRejectsOtherAccount(t *testing.T) {
	c, store, fake, st := connectFixture(t)
	fake.sub = "did:plc:mallory"
	w := httptest.NewRecorder()
	c.completeConnect(w, httptest.NewRequest("GET", "/auth/callback", nil), st, "code-1")
	if loc := w.Header().Get("Location"); !strings.Contains(loc, "status=error") {
		t.Fatalf("redirect = %q, want error", loc)
	}
	if fake.registered != nil {
		t.Fatal("registered a push for the wrong account")
	}
	if subs, _ := store.ForUser(context.Background(), "did:plc:alice"); len(subs) != 0 {
		t.Fatalf("subscription left behind: %v", subs)
	}
	if len(fake.revoked) != 2 {
		t.Fatalf("tokens not revoked: %v", fake.revoked)
	}
}

func TestConnectCleansUpWhenAppRefuses(t *testing.T) {
	c, store, fake, st := connectFixture(t)
	fake.registerCode = http.StatusForbidden
	w := httptest.NewRecorder()
	c.completeConnect(w, httptest.NewRequest("GET", "/auth/callback", nil), st, "code-1")
	loc := w.Header().Get("Location")
	if !strings.Contains(loc, "status=error") || !strings.Contains(loc, "wasn%27t+granted") {
		t.Fatalf("redirect = %q", loc)
	}
	if subs, _ := store.ForUser(context.Background(), "did:plc:alice"); len(subs) != 0 {
		t.Fatalf("subscription left behind: %v", subs)
	}
}

// Denying the permission sends the user back to the app, not to a JSON error.
func TestCallbackDeniedConnectRedirectsToApp(t *testing.T) {
	c, _, _, st := connectFixture(t)
	ctx := context.Background()
	if err := c.oauth.sessions.SaveOAuthState(ctx, "state-1", st); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	c.oauth.Callback(w, httptest.NewRequest("GET", "/auth/callback?error=access_denied&state=state-1", nil))
	loc := w.Header().Get("Location")
	if w.Code != http.StatusFound || !strings.HasPrefix(loc, "social.courier:/connect/callback?") ||
		!strings.Contains(loc, "status=error") || !strings.Contains(loc, "wasn%27t+granted") {
		t.Fatalf("status %d, redirect %q", w.Code, loc)
	}
}

// A successful connect turns the app's notifications on.
func TestConnectEnablesApp(t *testing.T) {
	c, _, _, st := connectFixture(t)
	var enabled string
	c.WithAppEnabler(func(_ context.Context, did, app string) error {
		enabled = did + " " + app
		return nil
	})
	c.completeConnect(httptest.NewRecorder(), httptest.NewRequest("GET", "/auth/callback", nil), st, "code-1")
	if enabled != "did:plc:alice social.colibri" {
		t.Fatalf("enabled %q", enabled)
	}
}
