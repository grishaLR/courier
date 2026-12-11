// Package detailslink signs the link a push carries to its notification's
// details, so the phone's notification extensions can fetch them without
// the app's session (which they don't have). A link names one
// notification, one account and one device, and expires.
package detailslink

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// TTL is how long a link works: long enough for a notification left on
// the lock screen over a weekend.
const TTL = 7 * 24 * time.Hour

// secretKey holds the signing key, shared by every machine. Deleting it
// voids every link already sent.
const secretKey = "secret:details_link"

var (
	ErrMalformed = errors.New("malformed link")
	ErrBadSig    = errors.New("bad signature")
	ErrExpired   = errors.New("link expired")
)

// Claims is what a link names.
type Claims struct {
	DID    string
	URI    string // the notification's record
	Device string // the device the push went to
	Exp    int64  // unix seconds
}

// Signer signs and checks links.
type Signer struct {
	key []byte
	now func() time.Time
}

// New makes a signer with the given key.
func New(key []byte) *Signer { return &Signer{key: key} }

// Load reads the shared key from Redis, making one if there is none yet.
func Load(ctx context.Context, rdb *redis.Client) (*Signer, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	// The first machine to start sets it; the rest read that one.
	if err := rdb.SetNX(ctx, secretKey, hex.EncodeToString(buf), 0).Err(); err != nil {
		return nil, err
	}
	v, err := rdb.Get(ctx, secretKey).Result()
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(v)
	if err != nil || len(key) < 16 {
		return nil, fmt.Errorf("%s is not a usable key", secretKey)
	}
	return New(key), nil
}

func (s *Signer) time() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

var b64 = base64.RawURLEncoding

// Sign makes a link token for the notification uri in did's inbox, sent to
// device. It's URL-safe.
func (s *Signer) Sign(did, uri, device string) string {
	exp := s.time().Add(TTL).Unix()
	body := b64.EncodeToString([]byte(strings.Join([]string{did, uri, device, strconv.FormatInt(exp, 10)}, "\n")))
	return body + "." + b64.EncodeToString(s.mac(body))
}

func (s *Signer) mac(body string) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte("details-link-v1\n" + body))
	return m.Sum(nil)[:16]
}

// Verify checks a token and returns what it names.
func (s *Signer) Verify(token string) (*Claims, error) {
	body, sig, ok := strings.Cut(token, ".")
	if !ok || body == "" {
		return nil, ErrMalformed
	}
	got, err := b64.DecodeString(sig)
	if err != nil {
		return nil, ErrMalformed
	}
	if !hmac.Equal(got, s.mac(body)) {
		return nil, ErrBadSig
	}
	raw, err := b64.DecodeString(body)
	if err != nil {
		return nil, ErrMalformed
	}
	parts := strings.Split(string(raw), "\n")
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" {
		return nil, ErrMalformed
	}
	exp, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return nil, ErrMalformed
	}
	if s.time().Unix() > exp {
		return nil, ErrExpired
	}
	return &Claims{DID: parts[0], URI: parts[1], Device: parts[2], Exp: exp}, nil
}
