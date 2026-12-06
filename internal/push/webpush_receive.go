package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
)

// This file is the receiving side of Web Push: Courier acting as the
// "user agent" for apps (such as Colibri) that can only deliver
// notifications by Web Push. Courier registers a subscription with the app,
// receives the encrypted push, and relays it to the user's device.

// WebPushReceiver holds a subscription's private keys. P256dh and Auth are the
// values handed to the sending application.
type WebPushReceiver struct {
	priv *ecdh.PrivateKey
	auth []byte
}

// NewWebPushReceiver creates a fresh subscription key pair and auth secret.
func NewWebPushReceiver() (*WebPushReceiver, error) {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		return nil, err
	}
	return &WebPushReceiver{priv: priv, auth: auth}, nil
}

// LoadWebPushReceiver restores a receiver from Export's output.
func LoadWebPushReceiver(privateKey, auth string) (*WebPushReceiver, error) {
	pk, err := base64.RawURLEncoding.DecodeString(privateKey)
	if err != nil {
		return nil, fmt.Errorf("webpush receiver: private key: %w", err)
	}
	priv, err := ecdh.P256().NewPrivateKey(pk)
	if err != nil {
		return nil, fmt.Errorf("webpush receiver: private key: %w", err)
	}
	a, err := base64.RawURLEncoding.DecodeString(auth)
	if err != nil || len(a) != 16 {
		return nil, errors.New("webpush receiver: auth secret must be 16 bytes")
	}
	return &WebPushReceiver{priv: priv, auth: a}, nil
}

// Export returns the private key and auth secret (base64url) for storage.
// Treat both as secrets: with them anyone can read the pushes.
func (r *WebPushReceiver) Export() (privateKey, auth string) {
	return base64.RawURLEncoding.EncodeToString(r.priv.Bytes()),
		base64.RawURLEncoding.EncodeToString(r.auth)
}

// P256dh is the public key to register with the sender (base64url).
func (r *WebPushReceiver) P256dh() string {
	return base64.RawURLEncoding.EncodeToString(r.priv.PublicKey().Bytes())
}

// Auth is the auth secret to register with the sender (base64url).
func (r *WebPushReceiver) Auth() string {
	return base64.RawURLEncoding.EncodeToString(r.auth)
}

// maxInboundWebPush bounds what Decrypt accepts; real pushes are ≤ 4096 bytes.
const maxInboundWebPush = 8192

// Decrypt opens an RFC 8291 / RFC 8188 "aes128gcm" message body.
func (r *WebPushReceiver) Decrypt(body []byte) ([]byte, error) {
	if len(body) > maxInboundWebPush {
		return nil, errors.New("webpush: message too large")
	}
	// Header: salt(16) | rs(4) | idlen(1) | keyid(idlen) — keyid is the
	// sender's ephemeral P-256 public key.
	if len(body) < 21 {
		return nil, errors.New("webpush: message too short")
	}
	salt := body[:16]
	rs := int(binary.BigEndian.Uint32(body[16:20]))
	idlen := int(body[20])
	if rs < 18 || len(body) < 21+idlen {
		return nil, errors.New("webpush: bad header")
	}
	senderPub, err := ecdh.P256().NewPublicKey(body[21 : 21+idlen])
	if err != nil {
		return nil, fmt.Errorf("webpush: sender key: %w", err)
	}
	ciphertext := body[21+idlen:]
	if len(ciphertext) == 0 {
		return nil, errors.New("webpush: empty message")
	}

	shared, err := r.priv.ECDH(senderPub)
	if err != nil {
		return nil, fmt.Errorf("webpush: ecdh: %w", err)
	}

	// RFC 8291 §3.4: IKM = HKDF(auth, ecdh_secret, "WebPush: info\0" || ua_public || as_public)
	keyInfo := "WebPush: info\x00" + string(r.priv.PublicKey().Bytes()) + string(senderPub.Bytes())
	ikm, err := hkdf.Key(sha256.New, shared, r.auth, keyInfo, 32)
	if err != nil {
		return nil, err
	}
	// RFC 8188 §2.2–2.3
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	baseNonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	var out []byte
	for seq := uint64(0); len(ciphertext) > 0; seq++ {
		n := min(rs, len(ciphertext))
		record := ciphertext[:n]
		ciphertext = ciphertext[n:]

		nonce := make([]byte, 12)
		copy(nonce, baseNonce)
		var s [8]byte
		binary.BigEndian.PutUint64(s[:], seq)
		for i := range s {
			nonce[4+i] ^= s[i]
		}
		plain, err := gcm.Open(nil, nonce, record, nil)
		if err != nil {
			return nil, errors.New("webpush: decryption failed")
		}
		// Strip padding: content, then a delimiter (0x02 last record, 0x01
		// otherwise), then zeros.
		i := len(plain) - 1
		for i >= 0 && plain[i] == 0 {
			i--
		}
		if i < 0 {
			return nil, errors.New("webpush: record has no delimiter")
		}
		last := len(ciphertext) == 0
		if (last && plain[i] != 2) || (!last && plain[i] != 1) {
			return nil, errors.New("webpush: bad record delimiter")
		}
		out = append(out, plain[:i]...)
	}
	return out, nil
}
