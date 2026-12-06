package inbound

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	"github.com/grishalr/courier-social/internal/registry"
)

// A real Colibri push (mention), as received by cmd/pushspike.
const colibriMention = `{
  "type": "message", "kind": "mention", "title": "New mention",
  "body": "@grisha's evil twin yo yo",
  "tag": "did:plc:xvzzrfy23bkutm5ie5gelvr4/3n3xw3ibwjs4r",
  "data": {
    "kind": "mention",
    "authorName": "resident atlien he/him",
    "authorAvatarUrl": "https://api.colibri.social/xrpc/social.colibri.beta.blob.get?did=did%3Aplc%3Axvzzrfy23bkutm5ie5gelvr4&variant=avatar",
    "messageAuthor": "did:plc:xvzzrfy23bkutm5ie5gelvr4",
    "body": "@grisha's evil twin yo yo",
    "deepLink": "social.colibri:/channel/did:plc:c2iyxzq2f37gd2d2b2whbu7y/social.colibri.beta.channel.text/3n3xtylmllj2f",
    "tag": "did:plc:xvzzrfy23bkutm5ie5gelvr4/3n3xw3ibwjs4r"
  }
}`

func colibriApp() registry.CatalogApp {
	return registry.CatalogApp{
		CollectionPrefix: "social.colibri",
		AppName:          "Colibri",
		AppURL:           "https://colibri.social",
		PushConnector: &registry.PushConnector{
			PermissionSet: "social.colibri.beta.permissionPush",
			Service:       "did:web:api.colibri.social#colibri_notifs",
			Register:      "social.colibri.beta.notification.registerPush",
			Fields: registry.PushFieldMap{
				Kind: "kind", Body: "data.body", ID: "tag",
				AuthorDID: "data.messageAuthor", AuthorName: "data.authorName",
				AuthorAvatar: "data.authorAvatarUrl", DeepLink: "data.deepLink",
			},
			DeepLinkRewrite: &registry.PrefixRewrite{From: "social.colibri:/channel/", To: "https://colibri.social/app/c/"},
		},
	}
}

func TestMapColibriMention(t *testing.T) {
	app := colibriApp()
	n, err := Map([]byte(colibriMention), &app)
	if err != nil {
		t.Fatal(err)
	}
	if n.Kind != "mention" || n.Body != "@grisha's evil twin yo yo" ||
		n.AuthorName != "resident atlien he/him" || n.AuthorDID != "did:plc:xvzzrfy23bkutm5ie5gelvr4" ||
		n.ID != "did:plc:xvzzrfy23bkutm5ie5gelvr4/3n3xw3ibwjs4r" {
		t.Fatalf("unexpected mapping: %+v", n)
	}
	if want := "https://colibri.social/app/c/did:plc:c2iyxzq2f37gd2d2b2whbu7y/social.colibri.beta.channel.text/3n3xtylmllj2f"; n.DeepLink != want {
		t.Fatalf("deep link = %s", n.DeepLink)
	}
	if !strings.HasPrefix(n.AuthorAvatar, "https://api.colibri.social/") {
		t.Fatalf("avatar = %s", n.AuthorAvatar)
	}
}

func TestMapRejectsUnsafeValues(t *testing.T) {
	app := colibriApp()
	app.PushConnector.DeepLinkRewrite = nil
	n, err := Map([]byte(`{"tag":"x","data":{"deepLink":"javascript:alert(1)","authorAvatarUrl":"http://x/a.png","messageAuthor":"not-a-did"}}`), &app)
	if err != nil {
		t.Fatal(err)
	}
	if n.DeepLink != "" || n.AuthorAvatar != "" || n.AuthorDID != "" {
		t.Fatalf("unsafe values kept: %+v", n)
	}
	if _, err := Map([]byte(`{"kind":"mention"}`), &app); err == nil {
		t.Fatal("push without id accepted")
	}
	if _, err := Map([]byte(`[1,2]`), &app); err == nil {
		t.Fatal("non-object accepted")
	}
}

type fixture struct {
	h         *Handler
	store     *Store
	srv       *httptest.Server
	mu        sync.Mutex
	got       []*Notification
	delivered chan struct{}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	registry.SetCatalog([]registry.CatalogApp{colibriApp()})
	t.Cleanup(func() { registry.SetCatalog(nil) })

	f := &fixture{store: NewStore(rdb), delivered: make(chan struct{}, 10)}
	r := chi.NewRouter()
	f.srv = httptest.NewServer(r)
	t.Cleanup(f.srv.Close)
	f.h = NewHandler(f.store, f.srv.URL, func(_ context.Context, n *Notification) {
		f.mu.Lock()
		f.got = append(f.got, n)
		f.mu.Unlock()
		f.delivered <- struct{}{}
	})
	r.Post("/inbound/webpush/{id}", f.h.ServeHTTP)
	return f
}

// send pushes msg to sub the way an app would, signed with vapid keys.
func (f *fixture) send(t *testing.T, sub *Subscription, p256dh, auth string, msg []byte, vapidPriv, vapidPub string) int {
	t.Helper()
	return f.sendTo(t, f.h.Endpoint(sub), p256dh, auth, msg, vapidPriv, vapidPub)
}

func (f *fixture) sendTo(t *testing.T, endpoint, p256dh, auth string, msg []byte, vapidPriv, vapidPub string) int {
	t.Helper()
	resp, err := webpush.SendNotification(msg, &webpush.Subscription{
		Endpoint: endpoint,
		Keys:     webpush.Keys{P256dh: p256dh, Auth: auth},
	}, &webpush.Options{VAPIDPublicKey: vapidPub, VAPIDPrivateKey: vapidPriv, Subscriber: "pds@colibri.social", TTL: 60})
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func (f *fixture) waitDelivered(t *testing.T) {
	t.Helper()
	select {
	case <-f.delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("notification not delivered")
	}
}

func TestInboundEndToEnd(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	sub, recv, err := f.store.Create(ctx, "did:plc:receiver", "social.colibri")
	if err != nil {
		t.Fatal(err)
	}
	priv, pub, _ := webpush.GenerateVAPIDKeys()

	if code := f.send(t, sub, recv.P256dh(), recv.Auth(), []byte(colibriMention), priv, pub); code != http.StatusCreated {
		t.Fatalf("status %d", code)
	}
	f.waitDelivered(t)
	f.mu.Lock()
	n := f.got[0]
	f.mu.Unlock()
	if n.ForDID != "did:plc:receiver" || n.Kind != "mention" || n.App.AppName != "Colibri" {
		t.Fatalf("delivered %+v", n)
	}

	// The first push pinned the sender's key: another key is refused.
	otherPriv, otherPub, _ := webpush.GenerateVAPIDKeys()
	if code := f.send(t, sub, recv.P256dh(), recv.Auth(), []byte(colibriMention), otherPriv, otherPub); code != http.StatusForbidden {
		t.Fatalf("forged sender: status %d, want 403", code)
	}
	// The original sender still works.
	if code := f.send(t, sub, recv.P256dh(), recv.Auth(), []byte(colibriMention), priv, pub); code != http.StatusCreated {
		t.Fatalf("status %d", code)
	}
	f.waitDelivered(t)

	// After disconnecting, the app is told the subscription is gone.
	if err := f.store.Delete(ctx, "did:plc:receiver", "social.colibri"); err != nil {
		t.Fatal(err)
	}
	if code := f.send(t, sub, recv.P256dh(), recv.Auth(), []byte(colibriMention), priv, pub); code != http.StatusGone {
		t.Fatalf("deleted subscription: status %d, want 410", code)
	}
}

func TestInboundRejectsUnsigned(t *testing.T) {
	f := newFixture(t)
	sub, _, err := f.store.Create(context.Background(), "did:plc:receiver", "social.colibri")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(f.h.Endpoint(sub), "application/octet-stream", bytes.NewReader([]byte("hello")))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", resp.StatusCode)
	}
	// Unknown ids look the same as deleted ones.
	resp, _ = http.Post(f.srv.URL+"/inbound/webpush/"+strings.Repeat("ab", 24), "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("unknown id: status %d, want 410", resp.StatusCode)
	}
}

func TestVAPIDAudienceMustMatch(t *testing.T) {
	f := newFixture(t)
	sub, recv, _ := f.store.Create(context.Background(), "did:plc:receiver", "social.colibri")
	priv, pub, _ := webpush.GenerateVAPIDKeys()
	endpoint := f.h.Endpoint(sub)              // the sender's token names this server…
	f.h.origin = "https://api.courier.example" // …but this server expects another name
	if code := f.sendTo(t, endpoint, recv.P256dh(), recv.Auth(), []byte(colibriMention), priv, pub); code != http.StatusUnauthorized {
		t.Fatalf("wrong audience: status %d, want 401", code)
	}
}

// The shipped catalog's Colibri connector must read real Colibri pushes.
func TestShippedCatalogColibriConnector(t *testing.T) {
	apps, err := registry.LoadCatalogFromFile("../../web/public/app_catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	registry.SetCatalog(apps)
	t.Cleanup(func() { registry.SetCatalog(nil) })
	app, ok := registry.CatalogPushConnector("social.colibri")
	if !ok {
		t.Fatal("catalog has no Colibri push connector")
	}
	if app.AppName != "Colibri" {
		t.Errorf("app name = %q", app.AppName)
	}
	n, err := Map([]byte(colibriMention), app)
	if err != nil {
		t.Fatal(err)
	}
	if n.Kind != "mention" || n.AuthorName == "" || n.AuthorDID == "" || n.Body == "" ||
		!strings.HasPrefix(n.DeepLink, "https://colibri.social/app/c/") {
		t.Fatalf("catalog mapping incomplete: %+v", n)
	}
}

func TestMapCapsFieldsAndDeepLinkHost(t *testing.T) {
	app := colibriApp()
	long := strings.Repeat("é", 3000)
	n, err := Map([]byte(`{"tag":"x","kind":"mention","data":{"body":"`+long+`","authorName":"`+long+`","deepLink":"social.colibri:/channel/abc"}}`), &app)
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Body) > maxBodyText || len(n.AuthorName) > maxAuthorName || !utf8.ValidString(n.Body) {
		t.Fatalf("fields not capped: body %d, name %d", len(n.Body), len(n.AuthorName))
	}
	if n.DeepLink != "https://colibri.social/app/c/abc" {
		t.Fatalf("own-site link dropped: %q", n.DeepLink)
	}
	for _, link := range []string{"https://evil.example/x", "https://colibri.social.evil.example/x", "http://colibri.social/x"} {
		n, _ := Map([]byte(`{"tag":"x","data":{"deepLink":"`+link+`"}}`), &app)
		if n.DeepLink != "" {
			t.Errorf("%s kept", link)
		}
	}
	if n, _ := Map([]byte(`{"tag":"x","data":{"deepLink":"https://www.colibri.social/x"}}`), &app); n.DeepLink == "" {
		t.Error("subdomain link dropped")
	}
	if _, err := Map([]byte(`{"tag":"`+strings.Repeat("a", 300)+`"}`), &app); err == nil {
		t.Error("oversized id accepted")
	}
}

// Reconnecting must not leave the old endpoint relaying.
func TestReconnectReplacesOldSubscription(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	first, _, _ := f.store.Create(ctx, "did:plc:a", "social.colibri")
	second, _, _ := f.store.Create(ctx, "did:plc:a", "social.colibri")
	if got, _ := f.store.Get(ctx, first.ID); got != nil {
		t.Fatal("old subscription still exists after reconnect")
	}
	if err := f.store.Delete(ctx, "did:plc:a", "social.colibri"); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.Get(ctx, second.ID); got != nil {
		t.Fatal("subscription survives disconnect")
	}
}

// A failed connect cleans up only its own subscription.
func TestDeleteSubscriptionKeepsNewerOne(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	failed, _, _ := f.store.Create(ctx, "did:plc:a", "social.colibri")
	f.store.rdb.HSet(ctx, subKey("other"), "did", "did:plc:a")                 // a concurrent connect's subscription…
	f.store.rdb.HSet(ctx, userSubsKey("did:plc:a"), "social.colibri", "other") // …now in the index
	if err := f.store.DeleteSubscription(ctx, "did:plc:a", "social.colibri", failed.ID); err != nil {
		t.Fatal(err)
	}
	subs, _ := f.store.ForUser(ctx, "did:plc:a")
	if subs["social.colibri"] != "other" {
		t.Fatalf("index entry for the newer subscription removed: %v", subs)
	}
	if got, _ := f.store.Get(ctx, failed.ID); got != nil {
		t.Fatal("failed subscription not removed")
	}
}

// Losing the connector from the catalog must not tell apps to drop everything.
func TestMissingConnectorIsUnavailableNotGone(t *testing.T) {
	f := newFixture(t)
	sub, recv, _ := f.store.Create(context.Background(), "did:plc:receiver", "social.colibri")
	registry.SetCatalog(nil)
	priv, pub, _ := webpush.GenerateVAPIDKeys()
	if code := f.send(t, sub, recv.P256dh(), recv.Auth(), []byte(colibriMention), priv, pub); code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", code)
	}
}
