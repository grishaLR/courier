package push

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"

	webpush "github.com/SherClockHolmes/webpush-go"
)

// RFC 8291 Appendix A test vector.
func TestDecryptRFC8291Vector(t *testing.T) {
	r, err := LoadWebPushReceiver(
		"q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94",
		"BTBZMqHH6r4Tts7J_aSIgg",
	)
	if err != nil {
		t.Fatal(err)
	}
	if want := "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"; r.P256dh() != want {
		t.Fatalf("public key = %s, want %s", r.P256dh(), want)
	}
	body, _ := base64.RawURLEncoding.DecodeString("DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN")
	got, err := r.Decrypt(body)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "When I grow up, I want to be a watermelon" {
		t.Fatalf("plaintext = %q", got)
	}
}

type captureClient struct{ body []byte }

func (c *captureClient) Do(req *http.Request) (*http.Response, error) {
	c.body, _ = io.ReadAll(req.Body)
	return &http.Response{StatusCode: 201, Body: io.NopCloser(bytes.NewReader(nil))}, nil
}

// Round trip against an independent sender implementation.
func TestDecryptRoundTripWithWebpushGo(t *testing.T) {
	r, err := NewWebPushReceiver()
	if err != nil {
		t.Fatal(err)
	}
	priv, pub, _ := webpush.GenerateVAPIDKeys()
	msg := []byte(`{"kind":"mention","text":"` + strings.Repeat("hi ", 500) + `"}`)
	cc := &captureClient{}
	_, err = webpush.SendNotification(msg, &webpush.Subscription{
		Endpoint: "https://push.example/x",
		Keys:     webpush.Keys{P256dh: r.P256dh(), Auth: r.Auth()},
	}, &webpush.Options{HTTPClient: cc, VAPIDPublicKey: pub, VAPIDPrivateKey: priv, Subscriber: "https://courier.social"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Decrypt(cc.body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("round trip mismatch")
	}

	// Export / Load keeps the same keys.
	pk, auth := r.Export()
	r2, err := LoadWebPushReceiver(pk, auth)
	if err != nil {
		t.Fatal(err)
	}
	if got2, err := r2.Decrypt(cc.body); err != nil || !bytes.Equal(got2, msg) {
		t.Fatalf("reloaded receiver failed: %v", err)
	}

	// Tampering is detected.
	cc.body[len(cc.body)-1] ^= 1
	if _, err := r.Decrypt(cc.body); err == nil {
		t.Fatal("tampered message decrypted")
	}
}

func TestDecryptRejectsGarbage(t *testing.T) {
	r, _ := NewWebPushReceiver()
	for _, b := range [][]byte{nil, make([]byte, 20), make([]byte, 100), make([]byte, maxInboundWebPush+1)} {
		if _, err := r.Decrypt(b); err == nil {
			t.Errorf("Decrypt(%d bytes) succeeded", len(b))
		}
	}
}
