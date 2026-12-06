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
	"strings"
	"time"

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
	pipe := s.rdb.TxPipeline()
	pipe.HSet(ctx, subKey(sub.ID), map[string]interface{}{
		"did":        sub.DID,
		"app":        sub.App,
		"privateKey": sub.PrivateKey,
		"auth":       sub.Auth,
		"createdAt":  sub.CreatedAt.Format(time.RFC3339),
	})
	pipe.HSet(ctx, userSubsKey(did), app, sub.ID)
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, nil, err
	}
	return sub, recv, nil
}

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
}

// NewHandler: baseURL is the public URL of this server (e.g.
// https://api.courier.social); endpoints are baseURL + Path(id).
func NewHandler(store *Store, baseURL string, deliver DeliverFunc) *Handler {
	return &Handler{store: store, origin: strings.TrimRight(baseURL, "/"), deliver: deliver, now: time.Now}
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
		http.Error(w, "unknown subscription", http.StatusGone)
		return
	}

	senderKey, err := h.verifyVAPID(r.Header.Get("Authorization"))
	if err != nil {
		log.Printf("inbound: %s for %s: rejected sender: %v", sub.App, sub.DID, err)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	expected := app.PushConnector.SenderKey
	if expected == "" {
		expected = sub.SenderKey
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
	w.WriteHeader(http.StatusCreated)
	// Deliver after responding: the app only needs to know we have it.
	go h.deliver(context.Background(), n)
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
	n := &Notification{
		App:          app,
		Kind:         lookup(doc, f.Kind),
		Body:         lookup(doc, f.Body),
		ID:           lookup(doc, f.ID),
		AuthorDID:    lookup(doc, f.AuthorDID),
		AuthorName:   lookup(doc, f.AuthorName),
		AuthorAvatar: lookup(doc, f.AuthorAvatar),
	}
	if n.ID == "" {
		return nil, errors.New("push has no id")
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
	if strings.HasPrefix(link, "https://") {
		n.DeepLink = link
	}
	return n, nil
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
