package push

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/grishalr/courier-social/internal/netguard"
)

func TestValidateWebPushEndpoint(t *testing.T) {
	cases := map[string]bool{
		"https://ntfy.sh/upAbCdEf123?up=1":             true,
		"https://push.example.org:8443/wpush/abc":      true,
		"http://ntfy.sh/up123":                         false,
		"https://127.0.0.1/x":                          false,
		"https://[::1]/x":                              false,
		"https://10.0.0.5/x":                           false,
		"https://169.254.169.254/latest":               false,
		"https://100.64.1.1/x":                         false,
		"https://[fdaa::1]/x":                          false,
		"https://[::ffff:192.168.1.1]/x":               false,
		"https://user:pw@ntfy.sh/x":                    false,
		"https:///nohost":                              false,
		"not a url":                                    false,
		"https://ntfy.sh/" + strings.Repeat("a", 1000): false,
	}
	for endpoint, ok := range cases {
		err := ValidateWebPushEndpoint(endpoint)
		if (err == nil) != ok {
			t.Errorf("ValidateWebPushEndpoint(%q) error = %v, want ok=%v", endpoint, err, ok)
		}
	}
}

func TestWebPushPayloadFitsLimit(t *testing.T) {
	n := &Notification{
		Title: "alice liked your post",
		Body:  strings.Repeat("héllo ", 2000),
		Data: map[string]string{
			"type":        "like",
			"uri":         "at://did:plc:abc/app.bsky.feed.post/123",
			"deepLink":    "https://bsky.app/profile/abc/post/123",
			"subjectText": strings.Repeat("x", 3000),
			"fromAvatar":  "https://cdn.example/a.jpg",
		},
	}
	b, err := webPushPayload(n)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > maxWebPushPayload {
		t.Fatalf("payload is %d bytes, limit %d", len(b), maxWebPushPayload)
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("payload is not valid JSON: %v", err)
	}
	if m["title"] != n.Title || m["uri"] != n.Data["uri"] || m["type"] != "like" {
		t.Fatalf("essential fields lost: %v", m)
	}
	if !strings.HasSuffix(m["body"], "…") {
		t.Fatalf("body was not truncated")
	}
}

func TestWebPushPayloadKeepsSmallMessagesWhole(t *testing.T) {
	n := &Notification{Title: "t", Body: "b", Data: map[string]string{"subjectText": "s", "fromAvatar": ""}}
	b, _ := webPushPayload(n)
	var m map[string]string
	json.Unmarshal(b, &m)
	if m["subjectText"] != "s" {
		t.Fatalf("subjectText dropped from small payload: %v", m)
	}
	if _, ok := m["fromAvatar"]; ok {
		t.Fatalf("empty field should be omitted: %v", m)
	}
}

func testSubscriptionKeys(t *testing.T) *WebPushKeys {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	rand.Read(auth)
	return &WebPushKeys{
		P256dh: base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		Auth:   base64.RawURLEncoding.EncodeToString(auth),
	}
}

func testDispatcher(t *testing.T) *Dispatcher {
	t.Helper()
	priv, pub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	return &Dispatcher{
		webPush:     &WebPushConfig{VAPIDPublicKey: pub, VAPIDPrivateKey: priv, Subscriber: "https://courier.social"},
		webPushHTTP: newWebPushHTTPClient(),
	}
}

// Endpoints that pass validation by hostname must still be refused if DNS
// sends the connection to a private address.
func TestWebPushRefusesPrivateDial(t *testing.T) {
	d := testDispatcher(t)
	// localhost resolves to loopback; validation only rejects IP literals.
	res := d.sendWebPush(&Notification{
		Token:       "https://localhost:1/up",
		Title:       "t",
		WebPushKeys: testSubscriptionKeys(t),
	})
	if res.Success || res.Err == nil || !strings.Contains(res.Err.Error(), "non-public") {
		t.Fatalf("expected dial to be refused, got %+v", res)
	}
}

func TestWebPushStatusHandling(t *testing.T) {
	for _, tc := range []struct {
		status          int
		success, badTok bool
	}{
		{http.StatusCreated, true, false},
		{http.StatusGone, false, true},
		{http.StatusNotFound, false, true},
		{http.StatusTooManyRequests, false, false},
	} {
		var gotEncoding, gotAuth, gotUrgency string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotEncoding, gotAuth, gotUrgency = r.Header.Get("Content-Encoding"), r.Header.Get("Authorization"), r.Header.Get("Urgency")
			w.WriteHeader(tc.status)
		}))
		d := testDispatcher(t)
		// The test server listens on loopback and its certificate is for
		// example.com: address it by that name and dial the listener directly,
		// bypassing the private-address guard this test is not about.
		tr := srv.Client().Transport.(*http.Transport).Clone()
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}
		d.webPushHTTP = &http.Client{Transport: tr}
		endpoint := "https://example.com/up"
		res := d.sendWebPush(&Notification{Token: endpoint, Title: "t", Body: "b", WebPushKeys: testSubscriptionKeys(t)})
		srv.Close()

		if res.Success != tc.success || res.BadToken != tc.badTok {
			t.Errorf("status %d: got success=%v badToken=%v err=%v", tc.status, res.Success, res.BadToken, res.Err)
		}
		if gotEncoding != "aes128gcm" || !strings.HasPrefix(gotAuth, "vapid t=") || gotUrgency != "high" {
			t.Errorf("status %d: unexpected headers enc=%q auth=%q urgency=%q", tc.status, gotEncoding, gotAuth, gotUrgency)
		}
	}
}

func TestWebPushMissingKeysIsBadToken(t *testing.T) {
	d := testDispatcher(t)
	res := d.sendWebPush(&Notification{Token: "https://ntfy.sh/up1", Title: "t"})
	if !res.BadToken {
		t.Fatalf("expected BadToken for missing keys, got %+v", res)
	}
}

// Required fields that alone exceed the limit must produce an error, not loop.
func TestWebPushPayloadOversizedRequiredFieldsErrors(t *testing.T) {
	n := &Notification{
		Title: "t",
		Body:  "hello world",
		Data:  map[string]string{"uri": "at://did:web:" + strings.Repeat("a", 3800)},
	}
	done := make(chan error, 1)
	go func() { _, err := webPushPayload(n); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected payload too large error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("webPushPayload did not return")
	}
}

// A huge third-party title is capped so the message still sends.
func TestWebPushPayloadCapsTitle(t *testing.T) {
	n := &Notification{Title: strings.Repeat("x", 5000), Body: "body"}
	b, err := webPushPayload(n)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(b) > maxWebPushPayload {
		t.Fatalf("payload %d bytes", len(b))
	}
}

// A payload just over the limit keeps most of its body.
func TestWebPushPayloadTrimsOnlyWhatIsNeeded(t *testing.T) {
	n := &Notification{Title: "t", Body: strings.Repeat("é", 2500)}
	b, err := webPushPayload(n)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(b) > maxWebPushPayload || len(b) < maxWebPushPayload-64 {
		t.Fatalf("payload %d bytes, want close to %d", len(b), maxWebPushPayload)
	}
}

func TestIsPublicAddrSpecialRanges(t *testing.T) {
	for _, a := range []string{
		"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "0.1.2.3",
		"240.0.0.1", "255.255.255.255", "198.18.0.1", "192.0.0.8",
		"::1", "::127.0.0.1", "::ffff:127.0.0.1", "fe80::1", "fd00::1", "fec0::1",
		"64:ff9b::a00:1",           // NAT64 → 10.0.0.1
		"64:ff9b::a9fe:a9fe",       // NAT64 → 169.254.169.254
		"2002:7f00:1::",            // 6to4 → 127.0.0.1
		"2001:0:0:0:0:0:f5ff:fffe", // Teredo → 10.0.0.1
	} {
		if netguard.IsPublicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s should not be public", a)
		}
	}
	for _, a := range []string{"1.1.1.1", "2606:4700:4700::1111", "64:ff9b::101:101", "2002:101:101::"} {
		if !netguard.IsPublicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s should be public", a)
		}
	}
}

func TestNormalizeVAPIDKeys(t *testing.T) {
	priv, _ := ecdh.P256().GenerateKey(rand.Reader)
	pub := base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes())
	privS := base64.RawURLEncoding.EncodeToString(priv.Bytes())

	gotPub, gotPriv, err := NormalizeVAPIDKeys(base64.URLEncoding.EncodeToString(priv.PublicKey().Bytes())+"\n", privS)
	if err != nil || gotPub != pub || gotPriv != privS {
		t.Fatalf("padded key not normalized: %q %v", gotPub, err)
	}
	other, _ := ecdh.P256().GenerateKey(rand.Reader)
	if _, _, err := NormalizeVAPIDKeys(base64.RawURLEncoding.EncodeToString(other.PublicKey().Bytes()), privS); err == nil {
		t.Fatal("mismatched pair accepted")
	}
	if _, _, err := NormalizeVAPIDKeys(pub, "not-a-key"); err == nil {
		t.Fatal("malformed private key accepted")
	}
}

func TestWebPushInvalidKeysIsBadToken(t *testing.T) {
	d := &Dispatcher{webPush: &WebPushConfig{}, webPushHTTP: http.DefaultClient}
	r := d.sendWebPush(&Notification{
		Token:       "https://push.example.com/x",
		Platform:    PlatformUnifiedPush,
		WebPushKeys: &WebPushKeys{P256dh: "BPkey", Auth: "authsecret"},
	})
	if !r.BadToken {
		t.Fatalf("want BadToken, got %+v", r)
	}
}

func TestTokenPrefixEndpoint(t *testing.T) {
	if got := TokenPrefix("https://ntfy.sh/upAbCdEf123456"); got != "ntfy.sh…123456" {
		t.Fatalf("got %q", got)
	}
	if got := TokenPrefix("abc"); got != "abc" {
		t.Fatalf("got %q", got)
	}
}

// Oversized app text must not push APNs/FCM payloads past 4 KB.
func TestFitNativePayload(t *testing.T) {
	big := strings.Repeat("é", 5000)
	n := fitNativePayload(&Notification{
		Title: big, Body: big,
		Data: map[string]string{
			"subjectText": big, "deepLink": "https://x/" + big, "uri": "at://did:plc:a/b/c",
			"fromDid": "did:plc:" + big, "type": "mention",
		},
	})
	b, _ := json.Marshal(map[string]any{"title": n.Title, "body": n.Body, "data": n.Data,
		"notification": map[string]string{"title": n.Title, "body": n.Body}})
	if len(b) > 4000 {
		t.Fatalf("payload %d bytes", len(b))
	}
	if n.Data["deepLink"] != "" || n.Data["fromDid"] != "" || n.Data["uri"] == "" || n.Data["type"] != "mention" {
		t.Fatalf("unexpected data: %v", n.Data)
	}
}

// The details link fits an ordinary push, and goes first when a push runs
// long.
func TestFitNativePayloadDetails(t *testing.T) {
	link := strings.Repeat("a", 300) + "." + strings.Repeat("b", 22)
	n := fitNativePayload(&Notification{Title: "hi", Body: "there", Data: map[string]string{DataDetails: link, "type": "like"}})
	if n.Data[DataDetails] != link {
		t.Fatalf("link dropped from a small push: %v", n.Data)
	}
	big := strings.Repeat("x", 5000)
	n = fitNativePayload(&Notification{Title: big, Body: big, Data: map[string]string{
		DataDetails: link, "subjectText": big, "type": "like",
		"fromAvatar": "https://x/" + strings.Repeat("y", 380), "appFavicon": "https://x/" + strings.Repeat("y", 380),
		"deepLink": "https://x/" + strings.Repeat("y", 380), "uri": "at://" + strings.Repeat("y", 390),
		"fromName": strings.Repeat("n", 120), "appName": strings.Repeat("n", 120), "fromHandle": strings.Repeat("n", 120),
	}})
	b, _ := json.Marshal(map[string]any{"data": n.Data, "notification": map[string]string{"title": n.Title, "body": n.Body}})
	if len(b) > 4000 {
		t.Fatalf("payload %d bytes", len(b))
	}
	if _, ok := n.Data[DataDetails]; ok {
		t.Fatalf("link kept in a push near the limit")
	}
	// Just over with the link: only the link goes.
	url := "https://x/" + strings.Repeat("u", 380)
	long := strings.Repeat("l", 650)
	n = fitNativePayload(&Notification{Title: strings.Repeat("t", 150), Body: strings.Repeat("b", 500), Data: map[string]string{
		DataDetails: long, "subjectText": strings.Repeat("s", 290), "type": "like",
		"fromAvatar": url, "appFavicon": url, "deepLink": url, "uri": url,
	}})
	if _, ok := n.Data[DataDetails]; ok || n.Data["subjectText"] == "" || len(n.Body) != 500 {
		t.Fatalf("link %v, text %d, body %d", ok, len(n.Data["subjectText"]), len(n.Body))
	}
}

// Escaping counts: text that grows when encoded (quotes, control
// characters) can't push the encoded payload past the limit.
func TestFitNativePayloadEscaped(t *testing.T) {
	esc := strings.Repeat("\x01", 140) // 6 bytes each, encoded
	link := strings.Repeat("a", 650)
	n := fitNativePayload(&Notification{Title: esc, Body: strings.Repeat("\"", 480), Data: map[string]string{
		DataDetails: link, "subjectText": strings.Repeat("\x02", 290), "type": "reply",
		"fromName": strings.Repeat("\x03", 120), "appName": strings.Repeat("\x04", 120),
	}})
	b, _ := json.Marshal(map[string]any{"data": n.Data, "title": n.Title, "body": n.Body,
		"notification": map[string]string{"title": n.Title, "body": n.Body}})
	if len(b) > 4000 {
		t.Fatalf("payload %d bytes", len(b))
	}
	if _, ok := n.Data[DataDetails]; ok {
		t.Fatal("link kept in a push that encodes near the limit")
	}
}

// Web Push drops the link before the preview.
func TestWebPushDropsLinkFirst(t *testing.T) {
	b, err := webPushPayload(&Notification{Title: "t", Body: strings.Repeat("b", 2400), Data: map[string]string{
		DataDetails: strings.Repeat("a", 700), "subjectText": strings.Repeat("s", 1000),
	}})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	json.Unmarshal(b, &m)
	if m[DataDetails] != "" || m["subjectText"] == "" {
		t.Fatalf("link %d bytes, preview %d bytes", len(m[DataDetails]), len(m["subjectText"]))
	}
}
