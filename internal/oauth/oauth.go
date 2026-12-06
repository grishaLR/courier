package oauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/grishalr/courier-social/internal/netguard"
)

// AuthServerMetadata from the PDS's .well-known/oauth-authorization-server
type AuthServerMetadata struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	PAREndpoint           string `json:"pushed_authorization_request_endpoint,omitempty"`
	RevocationEndpoint    string `json:"revocation_endpoint,omitempty"`
}

// TokenResponse from the auth server's token endpoint
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	Sub          string `json:"sub"`
	Scope        string `json:"scope"`
	ExpiresIn    int    `json:"expires_in,omitempty"`
}

// PARResponse from the pushed authorization request
type PARResponse struct {
	RequestURI string `json:"request_uri"`
}

// DIDDocument for resolving PDS endpoint
type DIDDocument struct {
	Service []DIDService `json:"service"`
}

type DIDService struct {
	Type            string `json:"type"`
	ServiceEndpoint string `json:"serviceEndpoint"`
}

// OAuthState stored in Redis during the auth flow
type OAuthState struct {
	CodeVerifier  string             `json:"codeVerifier"`
	DPoP          DPoPState          `json:"dpop"`
	DID           string             `json:"did"`
	AuthServer    AuthServerMetadata `json:"authServer"`
	Mobile        bool               `json:"mobile,omitempty"`
	RedirectURI   string             `json:"redirectUri,omitempty"`
	ClientMetaURL string             `json:"clientMetaUrl,omitempty"`
	// Set for a "connect an app" flow rather than a sign-in: the catalog
	// collection prefix of the app being connected.
	ConnectApp string `json:"connectApp,omitempty"`
	PDS        string `json:"pds,omitempty"`
}

type DPoPState struct {
	D string `json:"d"`
	X string `json:"x"`
	Y string `json:"y"`
}

// ResolveHandle resolves an AT Protocol handle to a DID.
func ResolveHandle(handle string) (string, error) {
	handle = strings.TrimPrefix(handle, "@")
	resp, err := HTTPClient.Get("https://public.api.bsky.app/xrpc/com.atproto.identity.resolveHandle?handle=" + url.QueryEscape(handle))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct {
		DID string `json:"did"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.DID == "" {
		return "", fmt.Errorf("could not resolve handle %s", handle)
	}
	return result.DID, nil
}

// ResolvePDS resolves a DID to its PDS endpoint.
func ResolvePDS(did string) (string, error) {
	if !strings.HasPrefix(did, "did:plc:") && !strings.HasPrefix(did, "did:web:") {
		return "", fmt.Errorf("unsupported DID method")
	}

	var docURL string
	if strings.HasPrefix(did, "did:plc:") {
		docURL = "https://plc.directory/" + did
	} else {
		host := strings.TrimPrefix(did, "did:web:")
		docURL = "https://" + host + "/.well-known/did.json"
	}

	resp, err := HTTPClient.Get(docURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var doc DIDDocument
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return "", err
	}

	for _, svc := range doc.Service {
		if svc.Type == "AtprotoPersonalDataServer" {
			if err := checkURL("PDS", svc.ServiceEndpoint); err != nil {
				return "", err
			}
			return strings.TrimRight(svc.ServiceEndpoint, "/"), nil
		}
	}
	return "", fmt.Errorf("no PDS found for %s", did)
}

// FetchAuthServerMetadata resolves a PDS to its authorization server and fetches
// the AS metadata. The PDS advertises its AS via /.well-known/oauth-protected-resource;
// for bsky.social users that points to https://bsky.social, while for self-hosted
// PDSes it typically points back at the PDS itself.
func FetchAuthServerMetadata(pdsURL string) (*AuthServerMetadata, error) {
	if err := checkURL("PDS", pdsURL); err != nil {
		return nil, err
	}
	prResp, err := HTTPClient.Get(pdsURL + "/.well-known/oauth-protected-resource")
	if err != nil {
		return nil, err
	}
	defer prResp.Body.Close()
	if prResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oauth-protected-resource returned %d", prResp.StatusCode)
	}
	var pr struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := json.NewDecoder(prResp.Body).Decode(&pr); err != nil {
		return nil, err
	}
	if len(pr.AuthorizationServers) == 0 {
		return nil, fmt.Errorf("no authorization_servers advertised by PDS %s", pdsURL)
	}
	asURL := strings.TrimRight(pr.AuthorizationServers[0], "/")
	if err := checkURL("authorization server", asURL); err != nil {
		return nil, err
	}

	resp, err := HTTPClient.Get(asURL + "/.well-known/oauth-authorization-server")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oauth-authorization-server returned %d", resp.StatusCode)
	}
	var meta AuthServerMetadata
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&meta); err != nil {
		return nil, err
	}
	// RFC 8414: the issuer must be the server we asked. Client assertions
	// are addressed to it.
	if strings.TrimRight(meta.Issuer, "/") != asURL {
		return nil, fmt.Errorf("authorization server issuer %q doesn't match %q", meta.Issuer, asURL)
	}
	if err := checkAuthServer(&meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

// GeneratePKCE creates a code verifier and S256 challenge.
func GeneratePKCE() (verifier, challenge string, err error) {
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return
	}
	verifier = base64URLEncode(b)
	h := sha256.Sum256([]byte(verifier))
	challenge = base64URLEncode(h[:])
	return
}

// GenerateDPoPKey creates an ephemeral P-256 ECDSA keypair.
func GenerateDPoPKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// DPoPKeyToState serializes a DPoP key for Redis storage.
func DPoPKeyToState(key *ecdsa.PrivateKey) DPoPState {
	return DPoPState{
		D: base64URLEncode(key.D.Bytes()),
		X: base64URLEncode(key.PublicKey.X.Bytes()),
		Y: base64URLEncode(key.PublicKey.Y.Bytes()),
	}
}

// DPoPKeyFromState deserializes a DPoP key from Redis.
func DPoPKeyFromState(state DPoPState) (*ecdsa.PrivateKey, error) {
	d, err := base64URLDecode(state.D)
	if err != nil {
		return nil, err
	}
	x, err := base64URLDecode(state.X)
	if err != nil {
		return nil, err
	}
	y, err := base64URLDecode(state.Y)
	if err != nil {
		return nil, err
	}
	key := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(x),
			Y:     new(big.Int).SetBytes(y),
		},
		D: new(big.Int).SetBytes(d),
	}
	return key, nil
}

// JWK returns the public key as a JWK map.
func JWK(key *ecdsa.PrivateKey) map[string]string {
	return map[string]string{
		"kty": "EC",
		"crv": "P-256",
		// RFC 7518: coordinates are always the full 32 bytes. big.Int.Bytes
		// drops leading zeros, which made about 1 in 128 keys invalid.
		"x": base64URLEncode(key.PublicKey.X.FillBytes(make([]byte, 32))),
		"y": base64URLEncode(key.PublicKey.Y.FillBytes(make([]byte, 32))),
	}
}

// JWKThumbprint computes the RFC 7638 thumbprint for a DPoP key.
func JWKThumbprint(key *ecdsa.PrivateKey) string {
	jwk := JWK(key)
	// Canonical JSON with sorted keys per RFC 7638
	j := fmt.Sprintf(`{"crv":"%s","kty":"%s","x":"%s","y":"%s"}`, jwk["crv"], jwk["kty"], jwk["x"], jwk["y"])
	h := sha256.Sum256([]byte(j))
	return base64URLEncode(h[:])
}

// CreateDPoPJWT creates a DPoP proof JWT for the authorization server.
func CreateDPoPJWT(key *ecdsa.PrivateKey, method, targetURL string, nonce string) (string, error) {
	return createDPoPJWT(key, method, targetURL, nonce, "")
}

// createDPoPJWT also binds the proof to an access token (RFC 9449 "ath")
// when accessToken is set, as resource servers require.
func createDPoPJWT(key *ecdsa.PrivateKey, method, targetURL, nonce, accessToken string) (string, error) {
	jwk := JWK(key)
	header := fmt.Sprintf(`{"alg":"ES256","typ":"dpop+jwt","jwk":{"kty":"%s","crv":"%s","x":"%s","y":"%s"}}`,
		jwk["kty"], jwk["crv"], jwk["x"], jwk["y"])

	payload := fmt.Sprintf(`{"jti":"%s","htm":"%s","htu":"%s","iat":%d`,
		uuid.New().String(), method, targetURL, time.Now().Unix())
	if nonce != "" {
		payload += fmt.Sprintf(`,"nonce":"%s"`, nonce)
	}
	if accessToken != "" {
		ath := sha256.Sum256([]byte(accessToken))
		payload += fmt.Sprintf(`,"ath":"%s"`, base64URLEncode(ath[:]))
	}
	payload += "}"

	signingInput := base64URLEncode([]byte(header)) + "." + base64URLEncode([]byte(payload))
	hash := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, hash[:])
	if err != nil {
		return "", err
	}

	// Encode r and s as fixed-size 32-byte big-endian
	rBytes := r.Bytes()
	sBytes := s.Bytes()
	sig := make([]byte, 64)
	copy(sig[32-len(rBytes):32], rBytes)
	copy(sig[64-len(sBytes):64], sBytes)

	return signingInput + "." + base64URLEncode(sig), nil
}

// PushAuthorizationRequest sends a PAR request and returns the request_uri and state.
// scope is the space-separated scope list; it must start with "atproto".
func PushAuthorizationRequest(authServer *AuthServerMetadata, clientMetadataURL, redirectURI, codeChallenge, loginHint, scope string, dpopKey *ecdsa.PrivateKey) (requestURI string, state string, err error) {
	if authServer.PAREndpoint == "" {
		return "", "", fmt.Errorf("authorization server doesn't support PAR")
	}
	state = uuid.New().String()
	form := url.Values{
		"client_id":             {clientMetadataURL},
		"response_type":         {"code"},
		"redirect_uri":          {redirectURI},
		"scope":                 {scope},
		"state":                 {state},
		"code_challenge":        {codeChallenge},
		"code_challenge_method": {"S256"},
		"login_hint":            {loginHint},
		"dpop_jkt":              {JWKThumbprint(dpopKey)},
	}
	status, body, err := postAuthServer(context.Background(), authServer, authServer.PAREndpoint, clientMetadataURL, form, dpopKey)
	if err != nil {
		return "", "", err
	}
	if status != 200 && status != 201 {
		return "", "", fmt.Errorf("PAR failed (%d): %.500s", status, body)
	}
	var par PARResponse
	if err := json.Unmarshal(body, &par); err != nil {
		return "", "", fmt.Errorf("PAR response parse error: %v (body: %.500s)", err, body)
	}
	if par.RequestURI == "" {
		return "", "", fmt.Errorf("PAR returned empty request_uri (body: %.500s)", body)
	}
	return par.RequestURI, state, nil
}

// BuildAuthorizationURL constructs the URL to redirect the user to.
func BuildAuthorizationURL(authServer *AuthServerMetadata, clientMetadataURL, requestURI string) string {
	return fmt.Sprintf("%s?client_id=%s&request_uri=%s",
		authServer.AuthorizationEndpoint,
		url.QueryEscape(clientMetadataURL),
		url.QueryEscape(requestURI),
	)
}

// ExchangeCodeForToken exchanges an authorization code for tokens.
func ExchangeCodeForToken(authServer *AuthServerMetadata, code, codeVerifier, clientMetadataURL, redirectURI string, dpopKey *ecdsa.PrivateKey) (*TokenResponse, error) {
	return tokenRequest(context.Background(), authServer, clientMetadataURL, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientMetadataURL},
		"code_verifier": {codeVerifier},
	}, dpopKey)
}

// RefreshToken trades a refresh token for new tokens. Refresh tokens are
// single-use: the response carries the one to use next time.
func RefreshToken(ctx context.Context, authServer *AuthServerMetadata, clientID, refreshToken string, dpopKey *ecdsa.PrivateKey) (*TokenResponse, error) {
	return tokenRequest(ctx, authServer, clientID, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
		"client_id":     {clientID},
	}, dpopKey)
}

// TokenError is an error response from a token endpoint.
type TokenError struct {
	Status int
	Code   string // the OAuth error code, e.g. "invalid_grant"
	Body   string
}

func (e *TokenError) Error() string {
	return fmt.Sprintf("token request failed (%d): %.500s", e.Status, e.Body)
}

func tokenRequest(ctx context.Context, authServer *AuthServerMetadata, clientID string, form url.Values, dpopKey *ecdsa.PrivateKey) (*TokenResponse, error) {
	status, body, err := postAuthServer(ctx, authServer, authServer.TokenEndpoint, clientID, form, dpopKey)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(body, &e)
		return nil, &TokenError{Status: status, Code: e.Error, Body: string(body)}
	}
	var token TokenResponse
	if err := json.Unmarshal(body, &token); err != nil {
		return nil, err
	}
	return &token, nil
}

// DPoPRequest calls a resource server (the user's PDS) with a DPoP-bound
// access token, retrying once with the server's DPoP nonce if it asks.
func DPoPRequest(ctx context.Context, key *ecdsa.PrivateKey, accessToken, method, targetURL string, header http.Header, body []byte) (int, []byte, error) {
	htu := targetURL
	if i := strings.IndexAny(htu, "?#"); i >= 0 {
		htu = htu[:i]
	}
	nonce := ""
	for attempt := 0; attempt < 2; attempt++ {
		proof, err := createDPoPJWT(key, method, htu, nonce, accessToken)
		if err != nil {
			return 0, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, targetURL, bytes.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		req.Header.Set("Authorization", "DPoP "+accessToken)
		req.Header.Set("DPoP", proof)
		resp, err := HTTPClient.Do(req)
		if err != nil {
			return 0, nil, err
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && nonce == "" && resp.Header.Get("DPoP-Nonce") != "" {
			nonce = resp.Header.Get("DPoP-Nonce")
			continue
		}
		return resp.StatusCode, respBody, nil
	}
	return 0, nil, fmt.Errorf("dpop nonce retry failed")
}

// RevokeToken asks the authorization server to revoke a token (RFC 7009).
// Best effort: errors are returned for logging only.
func RevokeToken(ctx context.Context, authServer *AuthServerMetadata, clientID, token string, key *ecdsa.PrivateKey) error {
	if authServer.RevocationEndpoint == "" || token == "" {
		return nil
	}
	status, _, err := postAuthServer(ctx, authServer, authServer.RevocationEndpoint, clientID,
		url.Values{"token": {token}, "client_id": {clientID}}, key)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("revocation returned %d", status)
	}
	return nil
}

// HTTPClient makes every OAuth and PDS request. PDS, authorization server and
// endpoint URLs come from DID documents and server metadata that anyone can
// publish, so it refuses private and loopback addresses. Tests may replace it.
var HTTPClient = netguard.NewClient(20 * time.Second)

// RequireHTTPS rejects non-https PDS and authorization server URLs. Tests
// that run against httptest servers turn it off.
var RequireHTTPS = true

// checkURL rejects URLs Courier shouldn't send requests to.
func checkURL(kind, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%s is not a valid URL", kind)
	}
	if u.User != nil {
		return fmt.Errorf("%s must not contain credentials", kind)
	}
	if RequireHTTPS && u.Scheme != "https" {
		return fmt.Errorf("%s must use https", kind)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("%s must use https", kind)
	}
	return nil
}

// checkAuthServer validates every endpoint Courier will call on an
// authorization server.
func checkAuthServer(m *AuthServerMetadata) error {
	for kind, u := range map[string]string{
		"authorization endpoint": m.AuthorizationEndpoint,
		"token endpoint":         m.TokenEndpoint,
		"PAR endpoint":           m.PAREndpoint,
	} {
		if err := checkURL(kind, u); err != nil {
			return err
		}
	}
	if m.RevocationEndpoint != "" {
		if err := checkURL("revocation endpoint", m.RevocationEndpoint); err != nil {
			return err
		}
	}
	return nil
}

func base64URLEncode(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

func base64URLDecode(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(s)
}
