package oauth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/grishalr/courier-social/internal/registry"
	"github.com/redis/go-redis/v9"
)

type SessionStore struct {
	rdb *redis.Client
}

type Session struct {
	DID       string    `json:"did"`
	Handle    string    `json:"handle,omitempty"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
	// Web: signed in on courier.social, not in an app. Apps are counted by
	// their devices; a web session has none, so it counts on its own.
	Web bool `json:"web,omitempty"`
}

const (
	// sessionIdle is how long a session lasts without use. Each use renews
	// it, so a signed-in app keeps working (and can still sign out and
	// disconnect its apps) as long as it's opened now and then.
	sessionIdle = 7 * 24 * time.Hour
	// sessionMaxAge caps a session however often it's used.
	sessionMaxAge = 90 * 24 * time.Hour
)

func NewSessionStore(rdb *redis.Client) *SessionStore {
	return &SessionStore{rdb: rdb}
}

// SaveOAuthState stores the OAuth flow state in Redis keyed by the state param.
func (s *SessionStore) SaveOAuthState(ctx context.Context, state string, oauthState *OAuthState) error {
	data, err := json.Marshal(oauthState)
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, "oauth_state:"+state, data, 10*time.Minute).Err()
}

// GetOAuthState retrieves and deletes the OAuth flow state (single-use).
func (s *SessionStore) GetOAuthState(ctx context.Context, state string) (*OAuthState, error) {
	data, err := s.rdb.GetDel(ctx, "oauth_state:"+state).Bytes()
	if err != nil {
		return nil, fmt.Errorf("invalid or expired state")
	}
	var oauthState OAuthState
	if err := json.Unmarshal(data, &oauthState); err != nil {
		return nil, err
	}
	return &oauthState, nil
}

// CreateSession creates a new session for an authenticated DID, for an app.
func (s *SessionStore) CreateSession(ctx context.Context, did, handle string) (string, error) {
	return s.CreateSessionFor(ctx, did, handle, false)
}

// CreateSessionFor creates a session; web marks a courier.social sign-in.
func (s *SessionStore) CreateSessionFor(ctx context.Context, did, handle string, web bool) (string, error) {
	token := generateSessionToken()
	session := Session{DID: did, Handle: handle, CreatedAt: time.Now().UTC(), Web: web}
	data, err := json.Marshal(session)
	if err != nil {
		return "", err
	}
	if err := s.rdb.Set(ctx, "session:"+token, data, sessionIdle).Err(); err != nil {
		return "", err
	}
	s.rdb.SAdd(ctx, registry.SessionsKey(did), token)
	return token, nil
}

// GetSession retrieves a session by token.
func (s *SessionStore) GetSession(ctx context.Context, token string) (*Session, error) {
	data, err := s.rdb.Get(ctx, "session:"+token).Bytes()
	if err != nil {
		return nil, fmt.Errorf("invalid or expired session")
	}
	var session Session
	if err := json.Unmarshal(data, &session); err != nil {
		return nil, err
	}
	// Listed under its account on every read: a session an older server
	// made during a deploy, after the one-time pass, is listed too.
	if session.DID != "" {
		s.rdb.SAdd(ctx, registry.SessionsKey(session.DID), token)
	}
	// Sessions created before CreatedAt existed have no age to check; they
	// still expire after sessionIdle without use.
	if !session.CreatedAt.IsZero() {
		age := time.Since(session.CreatedAt)
		if age > sessionMaxAge {
			s.rdb.Del(ctx, "session:"+token)
			s.rdb.SRem(ctx, registry.SessionsKey(session.DID), token)
			return nil, fmt.Errorf("invalid or expired session")
		}
		ttl := sessionIdle
		if left := sessionMaxAge - age; left < ttl {
			ttl = left
		}
		s.rdb.Expire(ctx, "session:"+token, ttl)
	} else {
		s.rdb.Expire(ctx, "session:"+token, sessionIdle)
	}
	return &session, nil
}

// DeleteSession removes a session.
func (s *SessionStore) DeleteSession(ctx context.Context, token string) error {
	if data, err := s.rdb.Get(ctx, "session:"+token).Bytes(); err == nil {
		var session Session
		if json.Unmarshal(data, &session) == nil && session.DID != "" {
			s.rdb.SRem(ctx, registry.SessionsKey(session.DID), token)
		}
	}
	return s.rdb.Del(ctx, "session:"+token).Err()
}

// Live returns the account's sessions that haven't expired, by
// registry.SessionHash, each marked true when it's a web session. Expired
// ones are dropped from its list as it goes.
func (s *SessionStore) Live(ctx context.Context, did string) (map[string]bool, error) {
	tokens, err := s.rdb.SMembers(ctx, registry.SessionsKey(did)).Result()
	if err != nil {
		return nil, err
	}
	live := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		data, err := s.rdb.Get(ctx, "session:"+t).Bytes()
		if err == redis.Nil {
			s.rdb.SRem(ctx, registry.SessionsKey(did), t)
			continue
		}
		if err != nil {
			return nil, err
		}
		var session Session
		json.Unmarshal(data, &session)
		live[registry.SessionHash(t)] = session.Web
	}
	return live, nil
}

// EndSessionHash ends the account's session whose SessionHash is h (a
// device removed from another device). Returns whether it found one.
func (s *SessionStore) EndSessionHash(ctx context.Context, did, h string) (bool, error) {
	if h == "" {
		return false, nil
	}
	tokens, err := s.rdb.SMembers(ctx, registry.SessionsKey(did)).Result()
	if err != nil {
		return false, err
	}
	for _, t := range tokens {
		if registry.SessionHash(t) == h {
			return true, s.DeleteSession(ctx, t)
		}
	}
	return false, nil
}

// IndexExisting lists sessions made before the per-account lists existed
// under their accounts. Runs once: a marker records that it finished.
func (s *SessionStore) IndexExisting(ctx context.Context) error {
	const done = "did_sessions:indexed"
	if n, _ := s.rdb.Exists(ctx, done).Result(); n > 0 {
		return nil
	}
	iter := s.rdb.Scan(ctx, 0, "session:*", 500).Iterator()
	indexed := 0
	for iter.Next(ctx) {
		key := iter.Val()
		data, err := s.rdb.Get(ctx, key).Bytes()
		if err != nil {
			continue
		}
		var session Session
		if json.Unmarshal(data, &session) != nil || session.DID == "" {
			continue
		}
		s.rdb.SAdd(ctx, registry.SessionsKey(session.DID), key[len("session:"):])
		indexed++
	}
	if err := iter.Err(); err != nil {
		return err
	}
	log.Printf("sessions: listed %d existing sessions under their accounts", indexed)
	return s.rdb.Set(ctx, done, "1", 0).Err()
}

func generateSessionToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}
