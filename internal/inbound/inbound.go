// Package inbound receives Web Push notifications that ATProto apps send to
// Courier on a user's behalf, and turns them into Courier notifications.
//
// Some apps keep their data private (e.g. Colibri's permissioned spaces), so
// Courier can't see their events on the firehose. Those apps can still push:
// the user lets Courier register a Web Push subscription with the app, the app
// encrypts each notification to that subscription, and Courier decrypts it and
// relays it like any other notification. The app decides what to send,
// including the user's own notification settings, mutes and blocks.
package inbound

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"

	"github.com/grishalr/courier-social/internal/push"
	"github.com/grishalr/courier-social/internal/registry"
)

// Subscription is one user's Web Push subscription with one app.
type Subscription struct {
	ID         string
	DID        string
	App        string // catalog collection prefix
	PrivateKey string // base64url P-256 private key
	Auth       string // base64url auth secret
	SenderKey  string // pinned VAPID public key of the app, once known
	CreatedAt  time.Time
}

// Notification is a decrypted, mapped push, ready for delivery.
type Notification struct {
	ForDID       string
	App          *registry.CatalogApp
	Kind         string
	Body         string
	ID           string
	AuthorDID    string
	AuthorName   string
	AuthorAvatar string
	DeepLink     string // https only; empty if the app gave none
}

// DeliverFunc hands a notification to Courier's delivery pipeline.
type DeliverFunc func(ctx context.Context, n *Notification)

type Store struct{ rdb *redis.Client }

func NewStore(rdb *redis.Client) *Store { return &Store{rdb: rdb} }

func subKey(id string) string       { return "inbound:" + id }
func userSubsKey(did string) string { return "inbound_user:" + did }

// Create makes a new subscription for did with app and returns it with fresh
// keys. Its endpoint is Handler's base URL + "/inbound/webpush/" + ID.
func (s *Store) Create(ctx context.Context, did, app string) (*Subscription, *push.WebPushReceiver, error) {
	recv, err := push.NewWebPushReceiver()
	if err != nil {
		return nil, nil, err
	}
	idBytes := make([]byte, 24) // the endpoint path is a bearer secret: 192 bits
	if _, err := rand.Read(idBytes); err != nil {
		return nil, nil, err
	}
	priv, auth := recv.Export()
	sub := &Subscription{
		ID:         hex.EncodeToString(idBytes),
		DID:        did,
		App:        app,
		PrivateKey: priv,
		Auth:       auth,
		CreatedAt:  time.Now().UTC(),
	}
	// Replace any earlier subscription with this app in the same step:
	// otherwise reconnecting would leave the old endpoint live, relaying
	// pushes that Disconnect could no longer reach.
	err = createScript.Run(ctx, s.rdb, []string{userSubsKey(did), subKey(sub.ID)},
		app, sub.ID, sub.DID, sub.App, sub.PrivateKey, sub.Auth, sub.CreatedAt.Format(time.RFC3339),
	).Err()
	if err != nil && err != redis.Nil {
		return nil, nil, err
	}
	return sub, recv, nil
}

// KEYS: user index, new subscription. ARGV: app, id, did, app, privateKey, auth, createdAt.
var createScript = redis.NewScript(`
local old = redis.call('HGET', KEYS[1], ARGV[1])
if old and old ~= ARGV[2] then
	redis.call('DEL', 'inbound:' .. old)
end
redis.call('HSET', KEYS[2], 'did', ARGV[3], 'app', ARGV[4], 'privateKey', ARGV[5], 'auth', ARGV[6], 'createdAt', ARGV[7])
redis.call('HSET', KEYS[1], ARGV[1], ARGV[2])
return 0
`)

// DeleteSubscription removes one subscription by id, and the user's index
// entry only if it still points at that id: a concurrent connect may have
// replaced it with a working subscription.
func (s *Store) DeleteSubscription(ctx context.Context, did, app, id string) error {
	err := deleteSubScript.Run(ctx, s.rdb, []string{userSubsKey(did), subKey(id)}, app, id).Err()
	if err == redis.Nil {
		return nil
	}
	return err
}

// KEYS: user index, subscription. ARGV: app, id.
var deleteSubScript = redis.NewScript(`
redis.call('DEL', KEYS[2])
if redis.call('HGET', KEYS[1], ARGV[1]) == ARGV[2] then
	redis.call('HDEL', KEYS[1], ARGV[1])
end
return 0
`)

func (s *Store) Get(ctx context.Context, id string) (*Subscription, error) {
	v, err := s.rdb.HGetAll(ctx, subKey(id)).Result()
	if err != nil {
		return nil, err
	}
	if len(v) == 0 {
		return nil, nil
	}
	created, _ := time.Parse(time.RFC3339, v["createdAt"])
	return &Subscription{
		ID: id, DID: v["did"], App: v["app"],
		PrivateKey: v["privateKey"], Auth: v["auth"], SenderKey: v["senderKey"],
		CreatedAt: created,
	}, nil
}

// ForUser returns the subscription id per app for did.
func (s *Store) ForUser(ctx context.Context, did string) (map[string]string, error) {
	return s.rdb.HGetAll(ctx, userSubsKey(did)).Result()
}

// Delete removes did's subscription with app. The app learns on its next push
// (410 Gone) and should drop the subscription on its side.
func (s *Store) Delete(ctx context.Context, did, app string) error {
	id, err := s.rdb.HGet(ctx, userSubsKey(did), app).Result()
	if err == redis.Nil {
		return nil
	}
	if err != nil {
		return err
	}
	pipe := s.rdb.TxPipeline()
	pipe.Del(ctx, subKey(id))
	pipe.HDel(ctx, userSubsKey(did), app)
	_, err = pipe.Exec(ctx)
	return err
}

// pinSenderKey records the app's VAPID key on first use; it fails if another
// request pinned a different key first.
func (s *Store) pinSenderKey(ctx context.Context, id, key string) (bool, error) {
	return s.rdb.HSetNX(ctx, subKey(id), "senderKey", key).Result()
}

// DeleteAllForUser removes every inbound subscription for did (account removal).
func (s *Store) DeleteAllForUser(ctx context.Context, did string) error {
	subs, err := s.ForUser(ctx, did)
	if err != nil {
		return err
	}
	pipe := s.rdb.TxPipeline()
	for _, id := range subs {
		pipe.Del(ctx, subKey(id))
	}
	pipe.Del(ctx, userSubsKey(did))
	_, err = pipe.Exec(ctx)
	return err
}

// Handler serves POST /inbound/webpush/{id}.
type Handler struct {
	store   *Store
	origin  string // scheme://host the VAPID "aud" claim must name
	deliver DeliverFunc
	now     func() time.Time
	// inflight bounds concurrent deliveries; when it's full the app is told
	// to retry later.
	inflight chan struct{}
}

const (
	maxInflight     = 64
	deliveryTimeout = 30 * time.Second
)

// NewHandler: baseURL is the public URL of this server (e.g.
// https://api.courier.social); endpoints are baseURL + Path(id).
func NewHandler(store *Store, baseURL string, deliver DeliverFunc) *Handler {
	return &Handler{
		store: store, origin: strings.TrimRight(baseURL, "/"), deliver: deliver, now: time.Now,
		inflight: make(chan struct{}, maxInflight),
	}
}

// Endpoint is the URL to register with the app for sub.
func (h *Handler) Endpoint(sub *Subscription) string {
	return h.origin + "/inbound/webpush/" + sub.ID
}

const maxBody = 8192

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	if len(id) != 48 {
		http.Error(w, "unknown subscription", http.StatusGone)
		return
	}
	sub, err := h.store.Get(ctx, id)
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if sub == nil {
		// RFC 8030 §7.3: 410 tells the app to drop the subscription. This is
		// how disconnecting reaches the app without a user token.
		http.Error(w, "unknown subscription", http.StatusGone)
		return
	}
	app, ok := registry.CatalogPushConnector(sub.App)
	if !ok {
		// The subscription exists but the catalog lost its connector (a bad
		// catalog deploy, or the default catalog after a load failure).
		// 410 would make the app drop every subscription for good; 503 makes
		// it retry once the catalog is fixed.
		log.Printf("inbound: no push connector for %s in the catalog", sub.App)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}

	authz := r.Header.Get("Authorization")
	expected := app.PushConnector.SenderKey
	if expected == "" {
		expected = sub.SenderKey
	}
	// Compare the claimed key with the pinned one before spending a
	// signature check on it.
	if expected != "" {
		if k, err := vapidKeyParam(authz); err != nil || k != expected {
			log.Printf("inbound: %s for %s: sender key does not match the pinned key", sub.App, sub.DID)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
	}
	senderKey, err := h.verifyVAPID(authz)
	if err != nil {
		log.Printf("inbound: %s for %s: rejected sender: %v", sub.App, sub.DID, err)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if expected == "" {
		if _, err := h.store.pinSenderKey(ctx, sub.ID, senderKey); err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if fresh, err := h.store.Get(ctx, sub.ID); err == nil && fresh != nil {
			expected = fresh.SenderKey
		}
	}
	if senderKey != expected {
		log.Printf("inbound: %s for %s: sender key does not match the pinned key", sub.App, sub.DID)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}
	recv, err := push.LoadWebPushReceiver(sub.PrivateKey, sub.Auth)
	if err != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	plain, err := recv.Decrypt(body)
	if err != nil {
		log.Printf("inbound: %s for %s: %v", sub.App, sub.DID, err)
		http.Error(w, "bad message", http.StatusBadRequest)
		return
	}
	n, err := Map(plain, app)
	if err != nil {
		log.Printf("inbound: %s for %s: %v", sub.App, sub.DID, err)
		// Accept it so the app doesn't retry a message we can't read.
		w.WriteHeader(http.StatusCreated)
		return
	}
	n.ForDID = sub.DID
	select {
	case h.inflight <- struct{}{}:
	default:
		// Busy: RFC 8030 push services retry on 429.
		w.Header().Set("Retry-After", "30")
		http.Error(w, "busy", http.StatusTooManyRequests)
		return
	}
	w.WriteHeader(http.StatusCreated)
	// Deliver after responding: the app only needs to know we have it.
	go func() {
		defer func() { <-h.inflight }()
		ctx, cancel := context.WithTimeout(context.Background(), deliveryTimeout)
		defer cancel()
		h.deliver(ctx, n)
	}()
}

// vapidKeyParam returns the k= key of a "vapid t=…, k=…" header, in the
// unpadded base64url form the catalog pins.
func vapidKeyParam(authz string) (string, error) {
	params, ok := strings.CutPrefix(authz, "vapid ")
	if !ok {
		return "", errors.New("missing vapid authorization")
	}
	for _, p := range strings.Split(params, ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(p), "k="); ok {
			raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(v, "="))
			if err != nil {
				return "", err
			}
			return base64.RawURLEncoding.EncodeToString(raw), nil
		}
	}
	return "", errors.New("vapid header has no k")
}

// verifyVAPID checks an RFC 8292 "vapid t=<jwt>, k=<key>" header: the JWT is
// signed by k, names this server as its audience and has not expired. It
// returns k.
func (h *Handler) verifyVAPID(authz string) (string, error) {
	params, ok := strings.CutPrefix(authz, "vapid ")
	if !ok {
		return "", errors.New("missing vapid authorization")
	}
	var token, key string
	for _, p := range strings.Split(params, ",") {
		p = strings.TrimSpace(p)
		if v, ok := strings.CutPrefix(p, "t="); ok {
			token = v
		} else if v, ok := strings.CutPrefix(p, "k="); ok {
			key = v
		}
	}
	if token == "" || key == "" {
		return "", errors.New("vapid header needs t and k")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(key, "="))
	if err != nil {
		return "", fmt.Errorf("vapid key: %w", err)
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
	if err != nil {
		return "", fmt.Errorf("vapid key: %w", err)
	}
	claims := jwt.MapClaims{}
	_, err = jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return pub, nil },
		jwt.WithValidMethods([]string{"ES256"}),
		jwt.WithAudience(h.origin),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(h.now),
	)
	if err != nil {
		return "", err
	}
	// RFC 8292 §2: exp no more than 24 hours ahead.
	if exp, err := claims.GetExpirationTime(); err == nil && exp.Sub(h.now()) > 24*time.Hour+5*time.Minute {
		return "", errors.New("vapid token expires too far ahead")
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// Map reads a decrypted push using the app's field map.
func Map(plain []byte, app *registry.CatalogApp) (*Notification, error) {
	var doc map[string]any
	if err := json.Unmarshal(plain, &doc); err != nil {
		return nil, fmt.Errorf("push is not a JSON object: %w", err)
	}
	f := app.PushConnector.Fields
	// The app's text ends up in APNs and FCM payloads (4 KB limits) and in
	// Redis keys, so cap every field.
	n := &Notification{
		App:          app,
		Kind:         truncate(lookup(doc, f.Kind), maxKind),
		Body:         truncate(lookup(doc, f.Body), maxBodyText),
		ID:           lookup(doc, f.ID),
		AuthorDID:    lookup(doc, f.AuthorDID),
		AuthorName:   truncate(lookup(doc, f.AuthorName), maxAuthorName),
		AuthorAvatar: lookup(doc, f.AuthorAvatar),
	}
	if n.ID == "" {
		return nil, errors.New("push has no id")
	}
	if len(n.ID) > maxID {
		return nil, errors.New("push id too long")
	}
	if len(n.AuthorDID) > maxURL {
		n.AuthorDID = ""
	}
	if len(n.AuthorAvatar) > maxURL {
		n.AuthorAvatar = ""
	}
	if n.AuthorDID != "" && !strings.HasPrefix(n.AuthorDID, "did:") {
		n.AuthorDID = ""
	}
	if !strings.HasPrefix(n.AuthorAvatar, "https://") {
		n.AuthorAvatar = ""
	}
	link := lookup(doc, f.DeepLink)
	if rw := app.PushConnector.DeepLinkRewrite; rw != nil && strings.HasPrefix(link, rw.From) {
		link = rw.To + strings.TrimPrefix(link, rw.From)
	}
	if len(link) <= maxURL && sameSite(link, app.AppURL) {
		n.DeepLink = link
	}
	return n, nil
}

const (
	maxKind       = 64
	maxBodyText   = 300
	maxAuthorName = 100
	maxID         = 256
	maxURL        = 512
)

// sameSite reports whether link is an https URL on the app's own host or a
// subdomain of it, so a push can't send a tap to an unrelated site.
func sameSite(link, appURL string) bool {
	l, err := url.Parse(link)
	if err != nil || l.Scheme != "https" || l.User != nil {
		return false
	}
	a, err := url.Parse(appURL)
	if err != nil || a.Hostname() == "" {
		return false
	}
	lh, ah := strings.ToLower(l.Hostname()), strings.ToLower(a.Hostname())
	return lh == ah || strings.HasSuffix(lh, "."+ah)
}

// truncate shortens s to at most n bytes on a UTF-8 boundary, adding "…".
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// lookup follows a dotted path ("data.authorName") to a string value.
func lookup(doc map[string]any, path string) string {
	if path == "" {
		return ""
	}
	var cur any = doc
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[part]
	}
	switch v := cur.(type) {
	case string:
		return v
	case float64, bool:
		return fmt.Sprint(v)
	}
	return ""
}
