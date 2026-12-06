package push

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"log"
	"net/http"
	"sync"

	"firebase.google.com/go/v4/messaging"
	"github.com/sideshow/apns2"
	"github.com/sideshow/apns2/payload"
	"github.com/sideshow/apns2/token"
)

type Notification struct {
	Title    string
	Body     string
	Token    string
	Platform string // "ios", "android" (FCM) or "unifiedpush" (Token is the endpoint URL)
	Data     map[string]string
	// WebPushKeys are required when Platform is "unifiedpush".
	WebPushKeys *WebPushKeys
	Category string // notification category for iOS / channel for Android
}

type Result struct {
	Token    string
	Success  bool
	BadToken bool
	Err      error
}

type APNsConfig struct {
	KeyPath  string // path to .p8 file (local dev)
	KeyData  string // raw .p8 key content (for env var / Fly deployment)
	KeyID    string
	TeamID   string
	BundleID string
	Sandbox  bool   // use sandbox/development endpoint
}

type Dispatcher struct {
	apnsClient  *apns2.Client
	fcmClient   *messaging.Client
	webPush     *WebPushConfig
	webPushHTTP *http.Client
	bundleID    string
	jobs       chan job
	wg         sync.WaitGroup
}

type job struct {
	notif    *Notification
	resultCh chan<- *Result
}

func NewDispatcher(apnsCfg *APNsConfig, fcmClient *messaging.Client, webPushCfg *WebPushConfig, workers int) (*Dispatcher, error) {
	d := &Dispatcher{
		fcmClient: fcmClient,
		webPush:   webPushCfg,
		jobs:      make(chan job, 1000),
	}
	if webPushCfg != nil {
		d.webPushHTTP = newWebPushHTTPClient()
	}

	if apnsCfg != nil {
		var authKey *ecdsa.PrivateKey
		var err error
		if apnsCfg.KeyData != "" {
			authKey, err = token.AuthKeyFromBytes([]byte(apnsCfg.KeyData))
		} else {
			authKey, err = token.AuthKeyFromFile(apnsCfg.KeyPath)
		}
		if err != nil {
			return nil, fmt.Errorf("apns auth key: %w", err)
		}
		tok := &token.Token{
			AuthKey: authKey,
			KeyID:   apnsCfg.KeyID,
			TeamID:  apnsCfg.TeamID,
		}
		client := apns2.NewTokenClient(tok)
		if apnsCfg.Sandbox {
			d.apnsClient = client.Development()
		} else {
			d.apnsClient = client.Production()
		}
		d.bundleID = apnsCfg.BundleID
	}

	for i := 0; i < workers; i++ {
		d.wg.Add(1)
		go d.worker()
	}

	return d, nil
}

func (d *Dispatcher) worker() {
	defer d.wg.Done()
	for j := range d.jobs {
		var result *Result
		switch j.notif.Platform {
		case "ios":
			result = d.sendAPNs(j.notif)
		case "android":
			result = d.sendFCM(j.notif)
		case PlatformUnifiedPush:
			result = d.sendWebPush(j.notif)
		default:
			result = &Result{Token: j.notif.Token, Err: fmt.Errorf("unknown platform: %s", j.notif.Platform)}
		}
		if j.resultCh != nil {
			j.resultCh <- result
		}
	}
}

func (d *Dispatcher) Send(notif *Notification) *Result {
	ch := make(chan *Result, 1)
	d.jobs <- job{notif: notif, resultCh: ch}
	return <-ch
}

func (d *Dispatcher) SendAsync(notif *Notification, resultCh chan<- *Result) {
	d.jobs <- job{notif: notif, resultCh: resultCh}
}

// UnifiedPushEnabled reports whether the server can deliver to UnifiedPush endpoints.
func (d *Dispatcher) UnifiedPushEnabled() bool { return d != nil && d.webPush != nil }

// VAPIDPublicKey returns the key clients pass to their distributor, or "" when
// UnifiedPush is not configured.
func (d *Dispatcher) VAPIDPublicKey() string {
	if !d.UnifiedPushEnabled() {
		return ""
	}
	return d.webPush.VAPIDPublicKey
}

func (d *Dispatcher) Close() {
	close(d.jobs)
	d.wg.Wait()
}

func (d *Dispatcher) sendAPNs(notif *Notification) *Result {
	if d.apnsClient == nil {
		return &Result{Token: notif.Token, Err: fmt.Errorf("APNs not configured")}
	}

	p := payload.NewPayload().
		AlertTitle(notif.Title).
		AlertBody(notif.Body).
		Sound("default").
		MutableContent()

	if notif.Category != "" {
		p.Category(notif.Category)
	}
	for k, v := range notif.Data {
		p.Custom(k, v)
	}

	n := &apns2.Notification{
		DeviceToken: notif.Token,
		Topic:       d.bundleID,
		Payload:     p,
	}

	resp, err := d.apnsClient.Push(n)
	if err != nil {
		return &Result{Token: notif.Token, Err: err}
	}

	if resp.StatusCode != 200 {
		badToken := resp.Reason == apns2.ReasonBadDeviceToken ||
			resp.Reason == apns2.ReasonUnregistered ||
			resp.Reason == apns2.ReasonExpiredToken
		log.Printf("apns: token %s… status %d reason %s", TokenPrefix(notif.Token), resp.StatusCode, resp.Reason)
		return &Result{Token: notif.Token, BadToken: badToken, Err: fmt.Errorf("apns: %s", resp.Reason)}
	}

	return &Result{Token: notif.Token, Success: true}
}

func androidChannelID(category string) string {
	switch category {
	case "like":
		return "likes"
	case "reply":
		return "replies"
	case "follow":
		return "follows"
	case "repost":
		return "reposts"
	case "mention":
		return "mentions"
	case "quote":
		return "quotes"
	default:
		return "other"
	}
}

func (d *Dispatcher) sendFCM(notif *Notification) *Result {
	if d.fcmClient == nil {
		return &Result{Token: notif.Token, Err: fmt.Errorf("FCM not configured")}
	}

	data := make(map[string]string, len(notif.Data)+2)
	for k, v := range notif.Data {
		data[k] = v
	}
	data["title"] = notif.Title
	data["body"] = notif.Body

	channelID := androidChannelID(notif.Category)
	msg := &messaging.Message{
		Token: notif.Token,
		Data:  data,
		Android: &messaging.AndroidConfig{
			Priority: "high",
			Notification: &messaging.AndroidNotification{
				Title:     notif.Title,
				Body:      notif.Body,
				ChannelID: channelID,
				Sound:     "default",
			},
		},
	}

	_, err := d.fcmClient.Send(context.Background(), msg)
	if err != nil {
		badToken := messaging.IsUnregistered(err) || messaging.IsInvalidArgument(err)
		if badToken {
			log.Printf("fcm: bad token %s…: %v", TokenPrefix(notif.Token), err)
		}
		return &Result{Token: notif.Token, BadToken: badToken, Err: err}
	}

	return &Result{Token: notif.Token, Success: true}
}

// TokenPrefix returns a short, log-safe prefix of a device token or endpoint.
func TokenPrefix(token string) string {
	if len(token) <= 8 {
		return token
	}
	return token[:8]
}
