package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Courier is a confidential OAuth client: it proves its identity to
// authorization servers with a JWT signed by its client key (RFC 7523,
// private_key_jwt), whose public half it publishes as a JWKS. Confidential
// clients may keep a session for as long as the user wants; a public
// client's sessions end after two weeks.
//
// Without a key (local development, which uses a loopback client ID)
// Courier is a public client.
var (
	clientKey   *ecdsa.PrivateKey
	clientKeyID string
)

// SetClientKey loads the client key: a PEM P-256 private key (PKCS#8 or
// SEC 1) and the key ID published with it.
func SetClientKey(pemData, keyID string) error {
	block, _ := pem.Decode([]byte(pemData))
	if block == nil {
		return fmt.Errorf("client key: no PEM block")
	}
	var key *ecdsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		ec, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return fmt.Errorf("client key: not an EC key")
		}
		key = ec
	} else if ec, err2 := x509.ParseECPrivateKey(block.Bytes); err2 == nil {
		key = ec
	} else {
		return fmt.Errorf("client key: %v", err)
	}
	if key.Curve != elliptic.P256() {
		return fmt.Errorf("client key: must be P-256")
	}
	if keyID == "" {
		return fmt.Errorf("client key: key ID is required")
	}
	clientKey, clientKeyID = key, keyID
	return nil
}

// Confidential reports whether Courier authenticates as a confidential client.
func Confidential() bool { return clientKey != nil }

// ClientJWKS is the public key set to publish at the client's jwks_uri.
func ClientJWKS() map[string]any {
	keys := []map[string]string{}
	if clientKey != nil {
		jwk := JWK(clientKey)
		jwk["kid"] = clientKeyID
		jwk["alg"] = "ES256"
		jwk["use"] = "sig"
		keys = append(keys, jwk)
	}
	return map[string]any{"keys": keys}
}

// clientAssertion signs a short-lived JWT naming clientID, for the
// authorization server identified by issuer.
func clientAssertion(clientID, issuer string) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "typ": "JWT", "kid": clientKeyID})
	now := time.Now().Unix()
	payload, _ := json.Marshal(map[string]any{
		"iss": clientID, "sub": clientID, "aud": issuer,
		"jti": uuid.New().String(), "iat": now, "exp": now + 60,
	})
	input := base64URLEncode(header) + "." + base64URLEncode(payload)
	hash := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, clientKey, hash[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64URLEncode(sig), nil
}

// usesClientAuth reports whether requests for clientID carry a client
// assertion: only with a key, and never for a loopback (development) client.
func usesClientAuth(clientID string) bool {
	return clientKey != nil && strings.HasPrefix(clientID, "https://")
}

// postAuthServer POSTs a form to an authorization server endpoint (PAR,
// token, revocation) with a DPoP proof and, for a confidential client, a
// fresh client assertion; it retries once with the server's DPoP nonce.
func postAuthServer(ctx context.Context, as *AuthServerMetadata, endpoint, clientID string, form url.Values, dpopKey *ecdsa.PrivateKey) (int, []byte, error) {
	if usesClientAuth(clientID) && as.Issuer == "" {
		return 0, nil, fmt.Errorf("authorization server metadata has no issuer")
	}
	nonce := ""
	for attempt := 0; attempt < 2; attempt++ {
		f := url.Values{}
		for k, v := range form {
			f[k] = v
		}
		if usesClientAuth(clientID) {
			assertion, err := clientAssertion(clientID, as.Issuer)
			if err != nil {
				return 0, nil, err
			}
			f.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
			f.Set("client_assertion", assertion)
		}
		proof, err := CreateDPoPJWT(dpopKey, "POST", endpoint, nonce)
		if err != nil {
			return 0, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(f.Encode()))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("DPoP", proof)
		resp, err := HTTPClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if (resp.StatusCode == 400 || resp.StatusCode == 401) && nonce == "" && resp.Header.Get("DPoP-Nonce") != "" {
			nonce = resp.Header.Get("DPoP-Nonce")
			continue
		}
		return resp.StatusCode, body, nil
	}
	return 0, nil, fmt.Errorf("dpop nonce retry failed")
}
