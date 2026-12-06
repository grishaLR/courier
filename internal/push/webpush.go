package push

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	webpush "github.com/SherClockHolmes/webpush-go"
)

// PlatformUnifiedPush marks a user whose DeviceToken is a UnifiedPush (Web Push)
// endpoint URL rather than an APNs/FCM token.
const PlatformUnifiedPush = "unifiedpush"

// WebPushKeys are the subscriber's RFC 8291 keys, base64url encoded.
type WebPushKeys struct {
	P256dh string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// WebPushConfig holds the VAPID (RFC 8292) key pair the server signs with.
// Generate one with `go run ./cmd/vapidkeys`.
type WebPushConfig struct {
	VAPIDPublicKey  string
	VAPIDPrivateKey string
	Subscriber      string // https URL or e-mail for the VAPID "sub" claim
}

// Per the UnifiedPush spec an encrypted message is at most 4096 bytes, which
// leaves 3993 bytes of cleartext. Stay under that with some margin.
const maxWebPushPayload = 3800

const maxEndpointLen = 1000

// webPushTimeout bounds one delivery end to end. A push server that accepts the
// connection and never answers would otherwise hold a sender for long.
const webPushTimeout = 10 * time.Second

// decodeWebPushKey accepts base64url with or without padding (RFC 8291 says
// unpadded) and, leniently, standard base64.
func decodeWebPushKey(s string) ([]byte, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "=")
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// ValidateWebPushKeys checks a subscription's keys: p256dh must be an
// uncompressed P-256 point (65 bytes) and auth a 16-byte secret. Keys that
// pass the length check but are wrong make every message undecryptable on
// the phone, while the push server still reports success.
func ValidateWebPushKeys(p256dh, auth string) error {
	pub, err := decodeWebPushKey(p256dh)
	if err != nil {
		return errors.New("pushKeys.p256dh is not valid base64url")
	}
	if len(pub) != 65 || pub[0] != 0x04 {
		return errors.New("pushKeys.p256dh must be a 65-byte uncompressed P-256 key")
	}
	if _, err := ecdh.P256().NewPublicKey(pub); err != nil {
		return errors.New("pushKeys.p256dh is not a valid P-256 point")
	}
	a, err := decodeWebPushKey(auth)
	if err != nil {
		return errors.New("pushKeys.auth is not valid base64url")
	}
	if len(a) != 16 {
		return errors.New("pushKeys.auth must be 16 bytes")
	}
	return nil
}

// NormalizeVAPIDKeys checks that the private key is a P-256 key and that the
// public key belongs to it, and returns both in the unpadded base64url form
// that webpush-go and UnifiedPush distributors expect.
func NormalizeVAPIDKeys(public, private string) (pub, priv string, err error) {
	privBytes, err := decodeWebPushKey(private)
	if err != nil {
		return "", "", errors.New("VAPID private key is not valid base64url")
	}
	key, err := ecdh.P256().NewPrivateKey(privBytes)
	if err != nil {
		return "", "", fmt.Errorf("VAPID private key: %w", err)
	}
	pubBytes, err := decodeWebPushKey(public)
	if err != nil {
		return "", "", errors.New("VAPID public key is not valid base64url")
	}
	if !bytes.Equal(pubBytes, key.PublicKey().Bytes()) {
		return "", "", errors.New("VAPID public key does not match the private key")
	}
	return base64.RawURLEncoding.EncodeToString(pubBytes), base64.RawURLEncoding.EncodeToString(privBytes), nil
}

// ValidateWebPushEndpoint checks an endpoint before it is stored. The endpoint
// comes from the client, so it must not let the server be pointed at itself or
// at hosts on its private network. Hostnames are checked again at dial time,
// because DNS can change after this check.
func ValidateWebPushEndpoint(endpoint string) error {
	if len(endpoint) > maxEndpointLen {
		return errors.New("endpoint too long")
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return errors.New("endpoint is not a valid URL")
	}
	if u.Scheme != "https" {
		return errors.New("endpoint must use https")
	}
	if u.Hostname() == "" || u.User != nil {
		return errors.New("endpoint must have a host and no credentials")
	}
	if addr, err := netip.ParseAddr(u.Hostname()); err == nil && !isPublicAddr(addr) {
		return errors.New("endpoint must not point at a private address")
	}
	return nil
}

// nonPublicPrefixes are special-purpose ranges that the netip predicates
// don't cover (IANA special-purpose registries, RFC 6890).
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // documentation
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, includes broadcast
	netip.MustParsePrefix("::/96"),           // IPv4-compatible (deprecated)
	netip.MustParsePrefix("100::/64"),        // discard
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("fec0::/10"),       // site-local (deprecated)
}

// Prefixes whose addresses embed an IPv4 address the traffic may end up at.
var (
	nat64Prefix  = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local   = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour    = netip.MustParsePrefix("2002::/16")
	teredoPrefix = netip.MustParsePrefix("2001::/32")
)

func isPublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() || a.IsPrivate() {
		// IsGlobalUnicast is false for loopback, link-local, multicast and
		// unspecified addresses.
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	if a.Is6() {
		b := a.As16()
		switch {
		case nat64Local.Contains(a):
			return false
		case nat64Prefix.Contains(a):
			return isPublicAddr(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
		case sixToFour.Contains(a):
			return isPublicAddr(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
		case teredoPrefix.Contains(a):
			// The client's IPv4 address is stored inverted in the last 4 bytes.
			return isPublicAddr(netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]}))
		}
	}
	return true
}

// newWebPushHTTPClient returns a client that refuses to connect to non-public
// addresses (whatever the hostname resolved to) and does not follow redirects.
func newWebPushHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 5 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			addr, err := netip.ParseAddr(host)
			if err != nil || !isPublicAddr(addr) {
				return fmt.Errorf("webpush: refusing to dial non-public address %s", host)
			}
			return nil
		},
	}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   webPushTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// maxWebPushTitle caps the title, which can carry third-party text such as a
// publication name.
const maxWebPushTitle = 256

// webPushPayload builds the JSON message the Android app decodes. It trims the
// optional fields, then the body, until the message fits the size limit, and
// returns an error if the required fields alone are too large.
func webPushPayload(notif *Notification) ([]byte, error) {
	msg := make(map[string]string, len(notif.Data)+2)
	for k, v := range notif.Data {
		if v != "" {
			msg[k] = v
		}
	}
	msg["title"] = truncateUTF8(notif.Title, maxWebPushTitle)
	msg["body"] = notif.Body

	var b []byte
	var err error
	for _, drop := range []string{"", "subjectText", "fromAvatar", "appFavicon", "fromDid"} {
		if drop != "" {
			delete(msg, drop)
		}
		if b, err = json.Marshal(msg); err != nil {
			return nil, err
		}
		if len(b) <= maxWebPushPayload {
			return b, nil
		}
	}
	// Cut the body by at least the overflow plus room for the ellipsis, so it
	// gets strictly shorter on every pass and the loop always ends.
	for msg["body"] != "" {
		overflow := len(b) - maxWebPushPayload
		keep := len(msg["body"]) - overflow - len("…")
		if keep <= 0 {
			msg["body"] = ""
		} else {
			msg["body"] = truncateUTF8(msg["body"], keep)
		}
		if b, err = json.Marshal(msg); err != nil {
			return nil, err
		}
		if len(b) <= maxWebPushPayload {
			return b, nil
		}
	}
	return nil, errors.New("webpush: payload too large")
}

// truncateUTF8 shortens s to at most n bytes plus an ellipsis, cutting on a
// character boundary.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func (d *Dispatcher) sendWebPush(notif *Notification) *Result {
	if d.webPush == nil {
		return &Result{Token: notif.Token, Err: fmt.Errorf("UnifiedPush not configured")}
	}
	if notif.WebPushKeys == nil || notif.WebPushKeys.P256dh == "" || notif.WebPushKeys.Auth == "" {
		// Without keys the message cannot be encrypted; the client must re-register.
		return &Result{Token: notif.Token, BadToken: true, Err: fmt.Errorf("webpush: missing subscription keys")}
	}
	if err := ValidateWebPushEndpoint(notif.Token); err != nil {
		return &Result{Token: notif.Token, BadToken: true, Err: fmt.Errorf("webpush: %w", err)}
	}
	if err := ValidateWebPushKeys(notif.WebPushKeys.P256dh, notif.WebPushKeys.Auth); err != nil {
		// Saved before keys were validated: nothing can ever be delivered.
		return &Result{Token: notif.Token, BadToken: true, Err: fmt.Errorf("webpush: %w", err)}
	}

	payload, err := webPushPayload(notif)
	if err != nil {
		return &Result{Token: notif.Token, Err: err}
	}

	ctx, cancel := context.WithTimeout(context.Background(), webPushTimeout)
	defer cancel()
	resp, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{
		Endpoint: notif.Token,
		Keys:     webpush.Keys{P256dh: notif.WebPushKeys.P256dh, Auth: notif.WebPushKeys.Auth},
	}, &webpush.Options{
		HTTPClient:      d.webPushHTTP,
		Subscriber:      d.webPush.Subscriber,
		VAPIDPublicKey:  d.webPush.VAPIDPublicKey,
		VAPIDPrivateKey: d.webPush.VAPIDPrivateKey,
		TTL:             24 * 60 * 60,
		Urgency:         webpush.UrgencyHigh,
	})
	if err != nil {
		return &Result{Token: notif.Token, Err: fmt.Errorf("webpush: %w", err)}
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return &Result{Token: notif.Token, Success: true}
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		// RFC 8030: the subscription has expired or been removed.
		return &Result{Token: notif.Token, BadToken: true, Err: fmt.Errorf("webpush: endpoint gone (%d)", resp.StatusCode)}
	default:
		return &Result{Token: notif.Token, Err: fmt.Errorf("webpush: push server returned %d", resp.StatusCode)}
	}
}
