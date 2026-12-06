package oauth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func setTestClientKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	if err := SetClientKey(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "k1"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clientKey, clientKeyID = nil, "" })
	return key
}

// verifyAssertion checks the JWT's ES256 signature and returns its claims.
func verifyAssertion(t *testing.T, key *ecdsa.PublicKey, jwt string) map[string]any {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", jwt)
	}
	sig, _ := base64URLDecode(parts[2])
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(key, hash[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("bad signature")
	}
	var header map[string]string
	h, _ := base64URLDecode(parts[0])
	json.Unmarshal(h, &header)
	if header["alg"] != "ES256" || header["kid"] != "k1" {
		t.Fatalf("header = %v", header)
	}
	var claims map[string]any
	p, _ := base64URLDecode(parts[1])
	json.Unmarshal(p, &claims)
	return claims
}

func TestTokenRequestSendsClientAssertion(t *testing.T) {
	key := setTestClientKey(t)
	const clientID = "https://courier.example/oauth-client-metadata.json"
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" {
			t.Errorf("assertion type = %q", r.Form.Get("client_assertion_type"))
		}
		got = append(got, verifyAssertion(t, &key.PublicKey, r.Form.Get("client_assertion")))
		if len(got) == 1 { // first try: ask for a DPoP nonce
			w.Header().Set("DPoP-Nonce", "n1")
			w.WriteHeader(400)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": "a", "refresh_token": "r2", "sub": "did:plc:me"})
	}))
	defer srv.Close()
	old := HTTPClient
	HTTPClient = srv.Client()
	defer func() { HTTPClient = old }()

	dpop, _ := GenerateDPoPKey()
	as := &AuthServerMetadata{Issuer: "https://as.example", TokenEndpoint: srv.URL + "/token"}
	tok, err := RefreshToken(t.Context(), as, clientID, "r1", dpop)
	if err != nil {
		t.Fatal(err)
	}
	if tok.RefreshToken != "r2" {
		t.Fatalf("refresh token = %q", tok.RefreshToken)
	}
	if len(got) != 2 {
		t.Fatalf("%d requests", len(got))
	}
	for _, c := range got {
		if c["iss"] != clientID || c["sub"] != clientID || c["aud"] != "https://as.example" {
			t.Errorf("claims = %v", c)
		}
	}
	if got[0]["jti"] == got[1]["jti"] {
		t.Error("the retry reused the assertion's jti")
	}
}

func TestNoClientAssertionForLoopbackClient(t *testing.T) {
	setTestClientKey(t)
	if usesClientAuth("http://127.0.0.1:8080?redirect_uri=x") {
		t.Fatal("loopback clients are public")
	}
}

func TestClientJWKSPublishesOnlyThePublicKey(t *testing.T) {
	setTestClientKey(t)
	keys := ClientJWKS()["keys"].([]map[string]string)
	if len(keys) != 1 || keys[0]["kid"] != "k1" || keys[0]["d"] != "" || keys[0]["x"] == "" {
		t.Fatalf("jwks = %v", keys)
	}
}

func TestTokenErrorCarriesCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer srv.Close()
	old := HTTPClient
	HTTPClient = srv.Client()
	defer func() { HTTPClient = old }()
	dpop, _ := GenerateDPoPKey()
	_, err := RefreshToken(t.Context(), &AuthServerMetadata{TokenEndpoint: srv.URL}, "http://127.0.0.1", "r", dpop)
	te, ok := err.(*TokenError)
	if !ok || te.Code != "invalid_grant" {
		t.Fatalf("err = %v", err)
	}
}
