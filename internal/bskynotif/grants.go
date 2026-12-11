// Package bskynotif reads a user's notifications from Bluesky itself,
// through an OAuth grant the user gives at sign-in, instead of building
// them from the firehose. Bluesky then applies everything the user set up
// there: mutes, muted threads, blocks, and notification filters such as
// "likes from people I follow only".
//
// The firehose (Spacedust) still says when something happened: an app.bsky
// event for a user with a grant triggers one fetch of their notification
// list, and whatever is new and unread is delivered.
package bskynotif

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/grishalr/courier-social/internal/oauth"
)

// Scope is the permission Courier asks for at sign-in: to call
// listNotifications on the Bluesky app view, and nothing else.
const Scope = "rpc:app.bsky.notification.listNotifications?aud=did:web:api.bsky.app%23bsky_appview"

// Grant is a user's stored OAuth session for reading their notifications.
type Grant struct {
	DID          string                   `json:"did"`
	PDS          string                   `json:"pds"`
	ClientID     string                   `json:"clientId"`
	AuthServer   oauth.AuthServerMetadata `json:"authServer"`
	DPoP         oauth.DPoPState          `json:"dpop"`
	AccessToken  string                   `json:"accessToken"`
	RefreshToken string                   `json:"refreshToken"`
	ExpiresAt    time.Time                `json:"expiresAt"`
}

// ErrNoGrant means the user hasn't given (or no longer has) a grant.
var ErrNoGrant = errors.New("no grant")

// Grants stores grants in Redis, encrypted with AES-GCM: a Redis leak alone
// doesn't hand out anyone's Bluesky session.
type Grants struct {
	rdb  *redis.Client
	aead cipher.AEAD
}

// NewGrants takes the base64 encoding of a 32-byte key.
func NewGrants(rdb *redis.Client, key string) (*Grants, error) {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, fmt.Errorf("grant key must be 32 bytes, base64")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Grants{rdb: rdb, aead: aead}, nil
}

func grantKey(did string) string { return "bsky_grant:" + did }
func lockKey(did string) string  { return "bsky_grant_lock:" + did }

// Keys returns every key holding a user's grant data.
func Keys(did string) []string {
	return []string{grantKey(did), lockKey(did), seenKey(did), fetchKey(did), expectKey(did), retryKey(did), upToKey(did)}
}

func (g *Grants) Has(ctx context.Context, did string) bool {
	n, err := g.rdb.Exists(ctx, grantKey(did)).Result()
	return err == nil && n > 0
}

func (g *Grants) load(ctx context.Context, did string) (*Grant, error) {
	sealed, err := g.rdb.Get(ctx, grantKey(did)).Bytes()
	if err == redis.Nil {
		return nil, ErrNoGrant
	}
	if err != nil {
		return nil, err
	}
	ns := g.aead.NonceSize()
	if len(sealed) < ns {
		return nil, fmt.Errorf("grant for %s is corrupt", did)
	}
	plain, err := g.aead.Open(nil, sealed[:ns], sealed[ns:], []byte(did))
	if err != nil {
		return nil, fmt.Errorf("grant for %s: %w", did, err)
	}
	var gr Grant
	if err := json.Unmarshal(plain, &gr); err != nil {
		return nil, err
	}
	return &gr, nil
}

// Save stores a grant. It has no expiry in Redis: the authorization server
// decides how long it lasts, and a dead one is deleted when refresh fails.
func (g *Grants) Save(ctx context.Context, gr *Grant) error {
	plain, err := json.Marshal(gr)
	if err != nil {
		return err
	}
	nonce := make([]byte, g.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	sealed := g.aead.Seal(nonce, nonce, plain, []byte(gr.DID))
	if err := g.rdb.Set(ctx, grantKey(gr.DID), sealed, 0).Err(); err != nil {
		return err
	}
	// Listed for sweeps; NX keeps when it was last fetched.
	return g.rdb.ZAddNX(ctx, grantsKey, redis.Z{Score: 0, Member: gr.DID}).Err()
}

// SaveFromSignIn stores the grant from a sign-in token response, if it
// carries the notifications scope and a refresh token. It also starts the
// user's "seen" mark now, so nothing from before sign-in is pushed.
func (g *Grants) SaveFromSignIn(ctx context.Context, st *oauth.OAuthState, tok *oauth.TokenResponse) error {
	if !hasScope(tok.Scope, Scope) || tok.RefreshToken == "" || st.PDS == "" {
		return nil
	}
	gr := &Grant{
		DID: tok.Sub, PDS: st.PDS, ClientID: st.ClientMetaURL, AuthServer: st.AuthServer, DPoP: st.DPoP,
		AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, ExpiresAt: expiry(tok),
	}
	if err := g.Save(ctx, gr); err != nil {
		return err
	}
	return g.rdb.SetNX(ctx, seenKey(tok.Sub), time.Now().UTC().Format(time.RFC3339Nano), 0).Err()
}

// Revoke ends the grant at the authorization server (best effort) and
// deletes everything stored for it.
func (g *Grants) Revoke(ctx context.Context, did string) {
	if gr, err := g.load(ctx, did); err == nil {
		if key, err := oauth.DPoPKeyFromState(gr.DPoP); err == nil {
			if err := oauth.RevokeToken(ctx, &gr.AuthServer, gr.ClientID, gr.RefreshToken, key); err != nil {
				log.Printf("bskynotif: revoke for %s: %v", did, err)
			}
		}
	}
	g.drop(ctx, did, Keys(did)...)
}

// drop deletes keys and takes did off the sweep list.
func (g *Grants) drop(ctx context.Context, did string, keys ...string) {
	g.rdb.Del(ctx, keys...)
	g.rdb.ZRem(ctx, grantsKey, did)
}

// token returns a usable grant, refreshing it first when its access token
// is expired or about to be (or when force is set, after a 401).
func (g *Grants) token(ctx context.Context, did string, force bool) (*Grant, error) {
	gr, err := g.load(ctx, did)
	if err != nil {
		return nil, err
	}
	if !force && time.Until(gr.ExpiresAt) > time.Minute {
		return gr, nil
	}
	stale := gr.RefreshToken

	// Refresh tokens are single-use: only one refresh may run at a time,
	// across every Courier machine. Whoever doesn't get the lock waits for
	// the new grant.
	for wait := 0; wait < 40; wait++ {
		ok, err := g.rdb.SetNX(ctx, lockKey(did), "1", 30*time.Second).Result()
		if err != nil {
			return nil, err
		}
		if ok {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		if gr, err = g.load(ctx, did); err != nil {
			return nil, err
		}
		if gr.RefreshToken != stale {
			return gr, nil // someone else refreshed
		}
	}
	defer g.rdb.Del(context.WithoutCancel(ctx), lockKey(did))

	// Re-read under the lock: another machine may have just refreshed.
	if gr, err = g.load(ctx, did); err != nil {
		return nil, err
	}
	if gr.RefreshToken != stale {
		return gr, nil
	}
	key, err := oauth.DPoPKeyFromState(gr.DPoP)
	if err != nil {
		return nil, err
	}
	tok, err := oauth.RefreshToken(ctx, &gr.AuthServer, gr.ClientID, gr.RefreshToken, key)
	if err != nil {
		var te *oauth.TokenError
		if errors.As(err, &te) && te.Code == "invalid_grant" {
			// Revoked, expired or replaced: the user has to sign in again
			// to give it back. Until then, the firehose path takes over.
			log.Printf("bskynotif: grant for %s ended: %s", did, te.Body)
			g.drop(ctx, did, grantKey(did))
			return nil, ErrNoGrant
		}
		return nil, err
	}
	if tok.Sub != "" && tok.Sub != did {
		g.drop(ctx, did, grantKey(did))
		return nil, fmt.Errorf("refresh for %s returned %s", did, tok.Sub)
	}
	gr.AccessToken, gr.ExpiresAt = tok.AccessToken, expiry(tok)
	if tok.RefreshToken != "" {
		gr.RefreshToken = tok.RefreshToken
	}
	if err := g.Save(ctx, gr); err != nil {
		return nil, err
	}
	return gr, nil
}

func expiry(tok *oauth.TokenResponse) time.Time {
	ttl := time.Duration(tok.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return time.Now().Add(ttl)
}

// hasScope reports whether the granted scopes include listNotifications.
// Servers may echo the scope back with the aud's "#" unescaped, so this
// matches on the method.
func hasScope(granted, _ string) bool {
	for _, s := range strings.Fields(granted) {
		if strings.HasPrefix(s, "rpc:app.bsky.notification.listNotifications") {
			return true
		}
	}
	return false
}
