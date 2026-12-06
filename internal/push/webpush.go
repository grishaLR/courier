package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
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

func isPublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() || a.IsMulticast() ||
		a.IsUnspecified() {
		return false
	}
	// Carrier-grade NAT (100.64.0.0/10) is not covered by IsPrivate.
	if a.Is4() && netip.MustParsePrefix("100.64.0.0/10").Contains(a) {
		return false
	}
	return true
}

// newWebPushHTTPClient returns a client that refuses to connect to non-public
// addresses (whatever the hostname resolved to) and does not follow redirects.
func newWebPushHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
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
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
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

	payload, err := webPushPayload(notif)
	if err != nil {
		return &Result{Token: notif.Token, Err: err}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
